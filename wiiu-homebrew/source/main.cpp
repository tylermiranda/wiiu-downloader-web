/*
 * Wii U Auto-Installer & Storage Manager (Aroma)
 *
 * Dual-mode Aroma companion homebrew for wiiu-downloader-web:
 *   1. Remote wiiload launch (manifest present on startup):
 *      Executes mode=install, mode=scan, or mode=uninstall, reports live progress
 *      and USB/SD storage telemetry to the server, and exits cleanly to Wii U Menu.
 *   2. Manual launch from Wii U Menu (no manifest on startup):
 *      Enters Keep-Awake Sync Mode — pauses Auto Power-Down (IMDisableAPD) without
 *      modifying System Settings, pulls queued WUP titles directly from wiiu-web
 *      over LAN HTTP (with Range resume, bypassing ftpiiu_plugin completely),
 *      installs each title straight to USB storage, cleans SD staging, supports
 *      GamePad screen standby ([Y]), smart auto-exit once downloads & queue finish
 *      ([X]), and instant return to Wii U Menu ([B] / [HOME]).
 */

#include <arpa/inet.h>
#include <ctype.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <stdarg.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/select.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <unistd.h>

#include <coreinit/energysaver.h>
#include <coreinit/filesystem_fsa.h>
#include <coreinit/mcp.h>
#include <coreinit/memdefaultheap.h>
#include <coreinit/messagequeue.h>
#include <coreinit/thread.h>
#include <coreinit/time.h>
#include <coreinit/title.h>
#include <mocha/mocha.h>
#include <sysapp/launch.h>
#include <vpad/input.h>
#include <whb/proc.h>

#include "ui.h"

#define SD_POSIX_INSTALL_DIR "fs:/vol/external01/install"
#define MANIFEST_PATH        "fs:/vol/external01/install/.wiiu-autoinstall.cfg"
#define RESULT_PATH          "fs:/vol/external01/install/.wiiu-autoinstall-result.cfg"
#define SYNC_AWAKE_PATH      "fs:/vol/external01/wiiu/apps/.wiiu-sync-awake"
#define SERVER_CFG_PATH      "fs:/vol/external01/wiiu/apps/.wiiu-downloader-server.cfg"
#define MCP_SD_INSTALL_ROOT  "/vol/app_sd/install"
#define SD_FSA_PATH          "/vol/external01"
#define USB1_PATH            "/vol/storage_usb01"
#define USB2_PATH            "/vol/storage_usb02"

#define MAX_JOBS 64
#define MAX_USB_TITLES 2048
#define MAX_PULL_FILES 512
#define HTTP_BUF_SIZE (64 * 1024)
#define SD_CHUNK_SIZE (256 * 1024) /* Exact WUT devoptab_fsa_write max single zero-copy DMA write */
#define SD_RING_SLOTS 8            /* 8 x 256 KiB = 2 MiB async write ring cushion */
#define SD_WRITER_STACK_SIZE (16 * 1024)
#define AUTO_EXIT_QUIET_SECS 300

typedef struct {
    char server_name[64];
    char host[128];
    int port;
} ServerConfig;

typedef struct {
    int64_t job_id;
    char folder[256];
    char name[256];
} InstallJob;

typedef struct {
    uint64_t title_id;
    char path[96];
    char name[160];
} UninstallJob;

typedef struct {
    char mode[16];
    char server_name[64];
    char trigger_label[160];
    char callback_host[128];
    int callback_port;
    bool delete_sd;
    int job_count;
    InstallJob jobs[MAX_JOBS];
    int uninstall_count;
    UninstallJob uninstalls[MAX_JOBS];
} Manifest;

typedef struct {
    char rel_path[192];
    uint64_t size;
} PullFileEntry;

typedef struct {
    char action[24];
    char server_name[64];
    bool downloads_active;
    int64_t job_id;
    char remote_folder[256];
    char title_name[256];
    bool delete_sd;
    bool auto_install;
    uint64_t total_bytes;
    int file_count;
    PullFileEntry *files;
    Manifest manifest;
} SyncNextResp;

typedef struct {
    volatile bool processing;
    volatile MCPError err;
} McpCallbackData;

typedef struct {
    char *data;
    size_t len;
    size_t cap;
} StrBuf;

typedef struct {
    OSThread thread;
    OSMessageQueue workQ;
    OSMessageQueue freeQ;
    OSMessage workMsgs[SD_RING_SLOTS + 2];
    OSMessage freeMsgs[SD_RING_SLOTS + 2];
    uint8_t *slots[SD_RING_SLOTS];
    int slotCount;
    uint8_t *stackBase;
    int fileFd;
    volatile bool writeError;
    bool active;
} AsyncSdWriter;

static UiState gUi;
static Manifest gManifest;
static Manifest gPullManifest;
static SyncNextResp gSyncResp;
static char gHttpHdrBuf[4096];
static char gHttpLeftoverBuf[4096];
static AsyncSdWriter gSdWriter __attribute__((aligned(16)));

static bool sbInit(StrBuf *sb, size_t initialCap) {
    sb->data = (char *)malloc(initialCap);
    if (!sb->data) {
        sb->len = 0;
        sb->cap = 0;
        return false;
    }
    sb->data[0] = '\0';
    sb->len = 0;
    sb->cap = initialCap;
    return true;
}

static void sbFree(StrBuf *sb) {
    if (sb->data) {
        free(sb->data);
        sb->data = NULL;
    }
    sb->len = 0;
    sb->cap = 0;
}

static bool sbEnsure(StrBuf *sb, size_t extra) {
    if (sb->len + extra + 1 <= sb->cap) {
        return true;
    }
    size_t newCap = sb->cap ? sb->cap * 2 : 4096;
    while (newCap < sb->len + extra + 1) {
        newCap *= 2;
    }
    char *next = (char *)realloc(sb->data, newCap);
    if (!next) {
        return false;
    }
    sb->data = next;
    sb->cap = newCap;
    return true;
}

static bool sbAppendf(StrBuf *sb, const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    int needed = vsnprintf(NULL, 0, fmt, ap);
    va_end(ap);
    if (needed < 0) return false;
    if (!sbEnsure(sb, (size_t)needed)) return false;

    va_start(ap, fmt);
    vsnprintf(sb->data + sb->len, sb->cap - sb->len, fmt, ap);
    va_end(ap);
    sb->len += (size_t)needed;
    return true;
}

static void mcpInstallCallback(MCPError err, void *rawData) {
    McpCallbackData *d = (McpCallbackData *)rawData;
    if (d->err == 0) {
        d->err = err;
    }
    d->processing = false;
}

static void glueMcpCallback(MCPInstallTitleInfo *info, McpCallbackData *data) {
    data->processing = true;
    data->err = 0;
    uint32_t *ptr = (uint32_t *)info;
    ptr[0] = (uint32_t)mcpInstallCallback;
    ptr[1] = (uint32_t)data;
}

static void trimLine(char *s) {
    size_t len = strlen(s);
    while (len > 0 && (s[len - 1] == '\r' || s[len - 1] == '\n' || s[len - 1] == ' ')) {
        s[--len] = '\0';
    }
}

static void copyBounded(char *dst, size_t dstSize, const char *src) {
    if (!dst || dstSize == 0) return;
    if (!src) {
        dst[0] = '\0';
        return;
    }
    size_t n = strlen(src);
    if (n >= dstSize) n = dstSize - 1;
    memcpy(dst, src, n);
    dst[n] = '\0';
}

static void jsonEscape(const char *in, char *out, size_t outSize) {
    size_t j = 0;
    for (size_t i = 0; in && in[i] && j + 2 < outSize; i++) {
        unsigned char c = (unsigned char)in[i];
        if (c == '"' || c == '\\') {
            if (j + 2 >= outSize) break;
            out[j++] = '\\';
            out[j++] = (char)c;
        } else if (c >= 0x20 && c <= 0x7E) {
            out[j++] = (char)c;
        } else {
            out[j++] = ' ';
        }
    }
    out[j] = '\0';
}

static void urlEncodeQuery(const char *in, char *out, size_t outSize) {
    static const char hex[] = "0123456789ABCDEF";
    size_t j = 0;
    for (size_t i = 0; in && in[i] && j + 1 < outSize; i++) {
        unsigned char c = (unsigned char)in[i];
        if (isalnum(c) || c == '-' || c == '_' || c == '.' || c == '~' || c == '/') {
            out[j++] = (char)c;
        } else {
            if (j + 3 >= outSize) break;
            out[j++] = '%';
            out[j++] = hex[(c >> 4) & 0x0F];
            out[j++] = hex[c & 0x0F];
        }
    }
    out[j] = '\0';
}

static bool isAllowedTitleHigh(uint32_t tidHigh) {
    return tidHigh == 0x00050000 ||
           tidHigh == 0x0005000E ||
           tidHigh == 0x0005000C ||
           tidHigh == 0x00050002;
}

static bool isAllowedTitleId(uint64_t tid) {
    return isAllowedTitleHigh((uint32_t)(tid >> 32));
}

static bool isUsbTitlePath(const char *p) {
    return p && strncmp(p, "/vol/storage_usb", 16) == 0;
}

static void formatHumanBytes(uint64_t bytes, char *out, size_t outSize) {
    const double gb = 1024.0 * 1024.0 * 1024.0;
    const double mb = 1024.0 * 1024.0;
    if ((double)bytes >= gb) {
        snprintf(out, outSize, "%.2f GB", (double)bytes / gb);
    } else {
        snprintf(out, outSize, "%.1f MB", (double)bytes / mb);
    }
}

static void mkdirsForDir(const char *dirPath) {
    char tmp[512];
    copyBounded(tmp, sizeof(tmp), dirPath);
    size_t len = strlen(tmp);
    while (len > 1 && tmp[len - 1] == '/') {
        tmp[--len] = '\0';
    }
    /* Skip "fs:/vol/external01" prefix */
    char *start = strstr(tmp, "/external01/");
    if (!start) {
        mkdir(tmp, 0777);
        return;
    }
    char *p = start + strlen("/external01/");
    for (; *p; p++) {
        if (*p == '/') {
            *p = '\0';
            mkdir(tmp, 0777);
            *p = '/';
        }
    }
    mkdir(tmp, 0777);
}

static void mkdirsForFile(const char *filePath) {
    char tmp[512];
    copyBounded(tmp, sizeof(tmp), filePath);
    char *slash = strrchr(tmp, '/');
    if (slash) {
        *slash = '\0';
        mkdirsForDir(tmp);
    }
}

/* ==================== Non-Blocking LAN HTTP Client ==================== */

static void tuneBulkRecvSocket(int fd) {
    int one = 1;
    int zero = 0;
    /* Enable RFC 1323 window scaling, SACK, and skip TCP slow-start on LAN */
    (void)setsockopt(fd, SOL_SOCKET, SO_WINSCALE, &one, sizeof(one));
    (void)setsockopt(fd, SOL_SOCKET, SO_TCPSACK, &one, sizeof(one));
    (void)setsockopt(fd, SOL_SOCKET, SO_NOSLOWSTART, &one, sizeof(one));
    (void)setsockopt(fd, SOL_SOCKET, SO_KEEPALIVE, &zero, sizeof(zero));
    (void)setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));

    /* Request max default-pool receive buffer (128 KiB -> 64 KiB fallback) before SYN */
    int rcvBuf = 128 * 1024;
    if (setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &rcvBuf, sizeof(rcvBuf)) != 0) {
        rcvBuf = 64 * 1024;
        (void)setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &rcvBuf, sizeof(rcvBuf));
    }
    int sndBuf = 32 * 1024;
    (void)setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &sndBuf, sizeof(sndBuf));
}

static int connectNonBlockingEx(const char *host, int port, int timeoutSec, bool bulkRecv) {
    if (!host || !host[0] || port <= 0) {
        return -1;
    }

    int fd = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (fd < 0) {
        return -1;
    }

    int one = 1;
    (void)setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));
    if (bulkRecv) {
        tuneBulkRecvSocket(fd);
    }

    int flags = fcntl(fd, F_GETFL, 0);
    if (flags >= 0) {
        fcntl(fd, F_SETFL, flags | O_NONBLOCK);
    }

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    addr.sin_port = htons((uint16_t)port);
    if (inet_pton(AF_INET, host, &addr.sin_addr) != 1) {
        close(fd);
        return -1;
    }

    int rc = connect(fd, (struct sockaddr *)&addr, sizeof(addr));
    if (rc != 0 && errno != EINPROGRESS) {
        close(fd);
        return -1;
    }

    fd_set wfds;
    FD_ZERO(&wfds);
    FD_SET(fd, &wfds);
    struct timeval tv;
    tv.tv_sec = timeoutSec;
    tv.tv_usec = 0;
    if (select(fd + 1, NULL, &wfds, NULL, &tv) <= 0) {
        close(fd);
        return -1;
    }

    int soErr = 0;
    socklen_t soLen = sizeof(soErr);
    if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &soErr, &soLen) != 0 || soErr != 0) {
        close(fd);
        return -1;
    }
    return fd;
}

static int connectNonBlocking(const char *host, int port, int timeoutSec) {
    return connectNonBlockingEx(host, port, timeoutSec, false);
}

static bool sendAllNonBlocking(int fd, const char *buf, size_t len) {
    size_t sent = 0;
    while (sent < len) {
        fd_set wfds;
        FD_ZERO(&wfds);
        FD_SET(fd, &wfds);
        struct timeval tv;
        tv.tv_sec = 5;
        tv.tv_usec = 0;
        if (select(fd + 1, NULL, &wfds, NULL, &tv) <= 0) {
            return false;
        }
        ssize_t n = send(fd, buf + sent, len - sent, 0);
        if (n < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR) {
                continue;
            }
            return false;
        }
        if (n == 0) {
            return false;
        }
        sent += (size_t)n;
    }
    return true;
}

static ssize_t recvTimeout(int fd, void *buf, size_t cap, int timeoutSec) {
    fd_set rfds;
    FD_ZERO(&rfds);
    FD_SET(fd, &rfds);
    struct timeval tv;
    tv.tv_sec = timeoutSec;
    tv.tv_usec = 0;
    int sel = select(fd + 1, &rfds, NULL, NULL, &tv);
    if (sel <= 0) {
        return -2; /* timeout */
    }
    ssize_t n = recv(fd, buf, cap, 0);
    if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)) {
        return -3; /* retryable */
    }
    return n;
}

/* Fast-path non-blocking recv: avoids per-packet select() IOS IPC when bytes are already queued */
static ssize_t recvFast(int fd, void *buf, size_t cap, int timeoutSec) {
    ssize_t n = recv(fd, buf, cap, 0);
    if (n >= 0) {
        return n;
    }
    if (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
        return -1;
    }
    return recvTimeout(fd, buf, cap, timeoutSec);
}

static bool parseHttpHeaders(
    int fd,
    int timeoutSec,
    int *outStatus,
    int64_t *outContentLength,
    char *leftoverBuf,
    size_t leftoverCap,
    size_t *outLeftoverLen
) {
    *outStatus = 0;
    *outContentLength = -1;
    *outLeftoverLen = 0;

    char *hdr = gHttpHdrBuf;
    const size_t hdrCap = sizeof(gHttpHdrBuf);
    size_t hlen = 0;
    char *sep = NULL;

    while (hlen + 1 < hdrCap) {
        ssize_t n = recvTimeout(fd, hdr + hlen, hdrCap - 1 - hlen, timeoutSec);
        if (n == -3) continue;
        if (n <= 0) return false;
        hlen += (size_t)n;
        hdr[hlen] = '\0';
        sep = strstr(hdr, "\r\n\r\n");
        if (sep) break;
    }
    if (!sep) return false;

    /* Status line: HTTP/1.x 200 OK */
    char *sp = strchr(hdr, ' ');
    if (!sp) return false;
    *outStatus = atoi(sp + 1);

    /* Case-insensitive Content-Length scan */
    *sep = '\0';
    char *line = strstr(hdr, "\r\n");
    while (line) {
        line += 2;
        if (strncasecmp(line, "Content-Length:", 15) == 0) {
            const char *val = line + 15;
            while (*val == ' ' || *val == '\t') val++;
            *outContentLength = strtoll(val, NULL, 10);
            break;
        }
        line = strstr(line, "\r\n");
    }

    size_t bodyStart = (size_t)((sep + 4) - hdr);
    if (hlen > bodyStart) {
        size_t extra = hlen - bodyStart;
        if (extra > leftoverCap) extra = leftoverCap;
        memcpy(leftoverBuf, hdr + bodyStart, extra);
        *outLeftoverLen = extra;
    }
    return true;
}

static bool postJsonHost(const char *host, int port, const char *endpointPath, const char *body, size_t bodyLen) {
    if (!host || !host[0] || port <= 0 || !body) {
        return false;
    }

    int fd = connectNonBlocking(host, port, 3);
    if (fd < 0) {
        return false;
    }

    char header[512];
    int headerLen = snprintf(
        header, sizeof(header),
        "POST %s HTTP/1.1\r\n"
        "Host: %s:%d\r\n"
        "Content-Type: application/json\r\n"
        "Content-Length: %zu\r\n"
        "Connection: close\r\n\r\n",
        endpointPath, host, port, bodyLen
    );
    bool ok = false;
    if (headerLen > 0 && headerLen < (int)sizeof(header)) {
        if (sendAllNonBlocking(fd, header, (size_t)headerLen) &&
            sendAllNonBlocking(fd, body, bodyLen)) {
            ok = true;
            char drain[256];
            (void)recvTimeout(fd, drain, sizeof(drain), 2);
        }
    }
    close(fd);
    return ok;
}

static bool postJsonToServer(const Manifest *m, const char *endpointPath, const char *body, size_t bodyLen) {
    return postJsonHost(m->callback_host, m->callback_port, endpointPath, body, bodyLen);
}

static bool httpGetText(const ServerConfig *sc, const char *endpointPath, char *outBuf, size_t outCap) {
    if (!sc || !sc->host[0] || sc->port <= 0 || !outBuf || outCap < 16) {
        return false;
    }

    int fd = connectNonBlocking(sc->host, sc->port, 4);
    if (fd < 0) {
        return false;
    }

    char req[512];
    int reqLen = snprintf(
        req, sizeof(req),
        "GET %s HTTP/1.1\r\n"
        "Host: %s:%d\r\n"
        "Connection: close\r\n\r\n",
        endpointPath, sc->host, sc->port
    );
    if (reqLen <= 0 || reqLen >= (int)sizeof(req) || !sendAllNonBlocking(fd, req, (size_t)reqLen)) {
        close(fd);
        return false;
    }

    int status = 0;
    int64_t contentLen = -1;
    size_t got = 0;
    if (!parseHttpHeaders(fd, 5, &status, &contentLen, outBuf, outCap - 1, &got) || status != 200) {
        close(fd);
        return false;
    }

    while (got + 1 < outCap) {
        if (contentLen >= 0 && (int64_t)got >= contentLen) {
            break;
        }
        size_t want = outCap - 1 - got;
        if (contentLen >= 0 && (size_t)(contentLen - (int64_t)got) < want) {
            want = (size_t)(contentLen - (int64_t)got);
        }
        ssize_t n = recvTimeout(fd, outBuf + got, want, 6);
        if (n == -3) continue;
        if (n == 0) break;
        if (n < 0) {
            close(fd);
            return false;
        }
        got += (size_t)n;
    }
    outBuf[got] = '\0';
    close(fd);
    return got > 0;
}

static void reportToServer(
    const Manifest *m,
    int64_t jobId,
    const char *folder,
    const char *status,
    uint64_t bytesDone,
    uint64_t bytesTotal,
    uint64_t usbFreeBytes,
    const char *errMsg
) {
    char escFolder[320];
    char escErr[320];
    jsonEscape(folder, escFolder, sizeof(escFolder));
    jsonEscape(errMsg ? errMsg : "", escErr, sizeof(escErr));

    char body[1152];
    int bodyLen = snprintf(
        body, sizeof(body),
        "{\"ftp_job_id\":%lld,\"remote_folder\":\"%s\",\"status\":\"%s\","
        "\"bytes_done\":%llu,\"bytes_total\":%llu,\"usb_free_bytes\":%llu,\"error\":\"%s\"}",
        (long long)jobId, escFolder, status,
        (unsigned long long)bytesDone, (unsigned long long)bytesTotal,
        (unsigned long long)usbFreeBytes, escErr
    );
    if (bodyLen > 0 && bodyLen < (int)sizeof(body)) {
        postJsonToServer(m, "/api/install/report", body, (size_t)bodyLen);
    }
}

static void reportSyncPullProgress(
    const ServerConfig *sc,
    int64_t jobId,
    const char *status,
    int filesDone,
    int filesTotal,
    const char *currentFile,
    uint64_t bytesDone,
    uint64_t bytesTotal,
    uint64_t speedBPS,
    const char *errMsg
) {
    char escFile[256];
    char escErr[256];
    jsonEscape(currentFile ? currentFile : "", escFile, sizeof(escFile));
    jsonEscape(errMsg ? errMsg : "", escErr, sizeof(escErr));

    char endpoint[96];
    snprintf(endpoint, sizeof(endpoint), "/api/sync/jobs/%lld/progress", (long long)jobId);

    char body[1024];
    int bodyLen = snprintf(
        body, sizeof(body),
        "{\"status\":\"%s\",\"files_done\":%d,\"files_total\":%d,\"current_file\":\"%s\","
        "\"bytes_done\":%llu,\"bytes_total\":%llu,\"speed_bps\":%llu,\"error\":\"%s\"}",
        status, filesDone, filesTotal, escFile,
        (unsigned long long)bytesDone, (unsigned long long)bytesTotal,
        (unsigned long long)speedBPS, escErr
    );
    if (bodyLen > 0 && bodyLen < (int)sizeof(body)) {
        postJsonHost(sc->host, sc->port, endpoint, body, (size_t)bodyLen);
    }
}

static void appendResultFile(int64_t jobId, const char *folder, const char *status, const char *errMsg) {
    FILE *f = fopen(RESULT_PATH, "a");
    if (!f) {
        return;
    }
    fprintf(f, "%lld|%s|%s|%s\n", (long long)jobId, folder, status, errMsg ? errMsg : "");
    fclose(f);
}

static void writeSyncAwakeMarker(bool active) {
    if (!active) {
        unlink(SYNC_AWAKE_PATH);
        return;
    }
    FILE *f = fopen(SYNC_AWAKE_PATH, "w");
    if (f) {
        fprintf(f, "sync_awake=1\n");
        fclose(f);
    }
}

static bool loadServerConfig(ServerConfig *sc) {
    memset(sc, 0, sizeof(*sc));
    FILE *f = fopen(SERVER_CFG_PATH, "r");
    if (!f) {
        return false;
    }
    char line[256];
    while (fgets(line, sizeof(line), f)) {
        trimLine(line);
        if (!line[0] || line[0] == '#') continue;
        if (strncmp(line, "server_name=", 12) == 0) {
            copyBounded(sc->server_name, sizeof(sc->server_name), line + 12);
        } else if (strncmp(line, "callback_host=", 14) == 0) {
            copyBounded(sc->host, sizeof(sc->host), line + 14);
        } else if (strncmp(line, "callback_port=", 14) == 0) {
            sc->port = atoi(line + 14);
        }
    }
    fclose(f);
    return sc->host[0] != '\0' && sc->port > 0;
}

static void saveServerConfig(const char *serverName, const char *host, int port) {
    if (!host || !host[0] || port <= 0) return;
    FILE *f = fopen(SERVER_CFG_PATH, "w");
    if (!f) return;
    if (serverName && serverName[0]) {
        fprintf(f, "server_name=%s\n", serverName);
    }
    fprintf(f, "callback_host=%s\n", host);
    fprintf(f, "callback_port=%d\n", port);
    fclose(f);
}

static bool fsaDirExists(FSAClientHandle fsa, const char *path) {
    FSADirectoryHandle dh;
    if (FSAOpenDir(fsa, path, &dh) == FS_ERROR_OK) {
        FSACloseDir(fsa, dh);
        return true;
    }
    return false;
}

static uint64_t getDeviceTotalBytes(FSAClientHandle fsa, const char *path) {
    if (!path) return 0;
    FSADeviceInfo info;
    memset(&info, 0, sizeof(info));
    if (FSAGetDeviceInfo(fsa, path, &info) == FS_ERROR_OK) {
        return info.deviceSizeInSectors * (uint64_t)info.deviceSectorSize;
    }
    return 0;
}

static uint64_t getDeviceFreeBytes(FSAClientHandle fsa, const char *path) {
    if (!path) return 0;
    uint64_t freeBytes = 0;
    if (FSAGetFreeSpaceSize(fsa, path, &freeBytes) == FS_ERROR_OK) {
        return freeBytes;
    }
    return 0;
}

static void refreshStorageCards(FSAClientHandle fsa, const char *usbPath, int usbTitleCount) {
    uint64_t usbTotal = getDeviceTotalBytes(fsa, usbPath);
    uint64_t usbFree  = getDeviceFreeBytes(fsa, usbPath);
    uint64_t sdTotal  = getDeviceTotalBytes(fsa, SD_FSA_PATH);
    uint64_t sdFree   = getDeviceFreeBytes(fsa, SD_FSA_PATH);
    uiSetStorage(&gUi, usbTotal, usbFree, sdTotal, sdFree, usbTitleCount);
}

static uint64_t posixDirSize(const char *dirPath) {
    DIR *d = opendir(dirPath);
    if (!d) return 0;
    uint64_t total = 0;
    struct dirent *ent;
    while ((ent = readdir(d)) != NULL) {
        if (strcmp(ent->d_name, ".") == 0 || strcmp(ent->d_name, "..") == 0) continue;
        char child[512];
        snprintf(child, sizeof(child), "%s/%s", dirPath, ent->d_name);
        struct stat st;
        if (stat(child, &st) == 0) {
            if (S_ISDIR(st.st_mode)) {
                total += posixDirSize(child);
            } else {
                total += (uint64_t)st.st_size;
            }
        }
    }
    closedir(d);
    return total;
}

static void removeDirRecursive(const char *dirPath) {
    DIR *d = opendir(dirPath);
    if (!d) return;
    struct dirent *ent;
    while ((ent = readdir(d)) != NULL) {
        if (strcmp(ent->d_name, ".") == 0 || strcmp(ent->d_name, "..") == 0) continue;
        char child[512];
        snprintf(child, sizeof(child), "%s/%s", dirPath, ent->d_name);
        struct stat st;
        if (stat(child, &st) == 0 && S_ISDIR(st.st_mode)) {
            removeDirRecursive(child);
        } else {
            unlink(child);
        }
    }
    closedir(d);
    rmdir(dirPath);
}

static void parseManifestLine(Manifest *m, char *line) {
    if (strncmp(line, "mode=", 5) == 0) {
        copyBounded(m->mode, sizeof(m->mode), line + 5);
    } else if (strncmp(line, "server_name=", 12) == 0) {
        copyBounded(m->server_name, sizeof(m->server_name), line + 12);
    } else if (strncmp(line, "trigger_label=", 14) == 0) {
        copyBounded(m->trigger_label, sizeof(m->trigger_label), line + 14);
    } else if (strncmp(line, "callback_host=", 14) == 0) {
        copyBounded(m->callback_host, sizeof(m->callback_host), line + 14);
    } else if (strncmp(line, "callback_port=", 14) == 0) {
        m->callback_port = atoi(line + 14);
    } else if (strncmp(line, "delete_sd=", 10) == 0) {
        m->delete_sd = (strcmp(line + 10, "1") == 0 || strcmp(line + 10, "true") == 0);
    } else if (strncmp(line, "job=", 4) == 0 && m->job_count < MAX_JOBS) {
        char *p = line + 4;
        char *bar1 = strchr(p, '|');
        if (!bar1) return;
        *bar1 = '\0';
        char *folder = bar1 + 1;
        char *bar2 = strchr(folder, '|');
        const char *name = folder;
        if (bar2) {
            *bar2 = '\0';
            name = bar2 + 1;
        }
        InstallJob *j = &m->jobs[m->job_count++];
        j->job_id = strtoll(p, NULL, 10);
        copyBounded(j->folder, sizeof(j->folder), folder);
        copyBounded(j->name, sizeof(j->name), name);
    } else if (strncmp(line, "uninstall=", 10) == 0 && m->uninstall_count < MAX_JOBS) {
        char *p = line + 10;
        char *bar1 = strchr(p, '|');
        if (!bar1) return;
        *bar1 = '\0';
        char *path = bar1 + 1;
        char *bar2 = strchr(path, '|');
        const char *name = p;
        if (bar2) {
            *bar2 = '\0';
            name = bar2 + 1;
        }
        UninstallJob *u = &m->uninstalls[m->uninstall_count++];
        u->title_id = strtoull(p, NULL, 16);
        copyBounded(u->path, sizeof(u->path), path);
        copyBounded(u->name, sizeof(u->name), name);
    }
}

static bool loadManifest(Manifest *m, bool requireEndMarker) {
    memset(m, 0, sizeof(*m));
    copyBounded(m->mode, sizeof(m->mode), "install");
    m->delete_sd = true;

    FILE *f = fopen(MANIFEST_PATH, "r");
    if (!f) {
        return false;
    }

    bool sawEnd = false;
    char line[768];
    while (fgets(line, sizeof(line), f)) {
        trimLine(line);
        if (!line[0]) continue;
        if (strcmp(line, "#END") == 0) {
            sawEnd = true;
            break;
        }
        if (line[0] == '#') continue;
        parseManifestLine(m, line);
    }
    fclose(f);

    if (requireEndMarker && !sawEnd) {
        return false;
    }
    if (m->callback_host[0] && m->callback_port > 0) {
        saveServerConfig(m->server_name, m->callback_host, m->callback_port);
    }
    if (strcmp(m->mode, "scan") == 0) {
        return true;
    }
    if (strcmp(m->mode, "uninstall") == 0) {
        return m->uninstall_count > 0;
    }
    return m->job_count > 0;
}

static bool parseSyncNextResponse(char *raw, const ServerConfig *sc, SyncNextResp *out) {
    memset(out, 0, sizeof(*out));
    copyBounded(out->manifest.mode, sizeof(out->manifest.mode), "install");
    copyBounded(out->manifest.callback_host, sizeof(out->manifest.callback_host), sc->host);
    out->manifest.callback_port = sc->port;
    copyBounded(out->manifest.server_name, sizeof(out->manifest.server_name), sc->server_name);
    out->manifest.delete_sd = true;
    out->delete_sd = true;
    out->auto_install = true;

    bool sawEnd = false;
    char *cursor = raw;
    while (cursor && *cursor) {
        char *nl = strchr(cursor, '\n');
        if (nl) *nl = '\0';
        trimLine(cursor);
        if (strcmp(cursor, "#END") == 0) {
            sawEnd = true;
            break;
        }
        if (cursor[0] && cursor[0] != '#') {
            if (strncmp(cursor, "action=", 7) == 0) {
                copyBounded(out->action, sizeof(out->action), cursor + 7);
                if (strcmp(out->action, "scan") == 0 || strcmp(out->action, "uninstall") == 0 || strcmp(out->action, "install") == 0) {
                    copyBounded(out->manifest.mode, sizeof(out->manifest.mode), out->action);
                }
            } else if (strncmp(cursor, "downloads_active=", 17) == 0) {
                out->downloads_active = (strcmp(cursor + 17, "1") == 0);
            } else if (strncmp(cursor, "job_id=", 7) == 0) {
                out->job_id = strtoll(cursor + 7, NULL, 10);
            } else if (strncmp(cursor, "remote_folder=", 14) == 0) {
                copyBounded(out->remote_folder, sizeof(out->remote_folder), cursor + 14);
            } else if (strncmp(cursor, "title_name=", 11) == 0) {
                copyBounded(out->title_name, sizeof(out->title_name), cursor + 11);
            } else if (strncmp(cursor, "auto_install=", 13) == 0) {
                out->auto_install = (strcmp(cursor + 13, "1") == 0 || strcmp(cursor + 13, "true") == 0);
            } else if (strncmp(cursor, "total_bytes=", 12) == 0) {
                out->total_bytes = strtoull(cursor + 12, NULL, 10);
            } else if (strncmp(cursor, "file=", 5) == 0) {
                if (!out->files) {
                    out->files = (PullFileEntry *)calloc(MAX_PULL_FILES, sizeof(PullFileEntry));
                }
                if (out->files && out->file_count < MAX_PULL_FILES) {
                    char *p = cursor + 5;
                    char *bar = strchr(p, '|');
                    if (bar) {
                        *bar = '\0';
                        PullFileEntry *fe = &out->files[out->file_count++];
                        copyBounded(fe->rel_path, sizeof(fe->rel_path), p);
                        fe->size = strtoull(bar + 1, NULL, 10);
                    }
                }
            } else {
                if (strncmp(cursor, "server_name=", 12) == 0) {
                    copyBounded(out->server_name, sizeof(out->server_name), cursor + 12);
                } else if (strncmp(cursor, "delete_sd=", 10) == 0) {
                    out->delete_sd = (strcmp(cursor + 10, "1") == 0 || strcmp(cursor + 10, "true") == 0);
                }
                parseManifestLine(&out->manifest, cursor);
            }
        }
        if (!nl) break;
        cursor = nl + 1;
    }
    return sawEnd && out->action[0] != '\0';
}

static void freeSyncNextResp(SyncNextResp *r) {
    if (r && r->files) {
        free(r->files);
        r->files = NULL;
    }
}

static const char *describeMCPError(uint32_t code) {
    switch (code) {
        case 0xFFFBF3E2: return "Missing title.tmd in install folder (0xFFFBF3E2)";
        case 0xFFFBF43F: return "Corrupt or incomplete WUP files (0xFFFBF43F)";
        case 0xFFFBF440: return "Invalid or unsigned ticket - check Aroma sigpatches (0xFFFBF440)";
        case 0xFFFBF441: return "Invalid title.tik / signature check failed (0xFFFBF441)";
        case 0xFFFBF446: return "Bad title.tik / missing sigpatches (0xFFFBF446)";
        case 0xFFFCFFE9: return "USB storage access failed - check USB drive (0xFFFCFFE9)";
        case 0xFFFBFFCB: return "Not enough free space on USB drive (0xFFFBFFCB)";
        case 0xFFFBF27B: return "Install base game to USB first before DLC/update (0xFFFBF27B)";
        default: return NULL;
    }
}

/* Queries MCP for all installed USB titles (allocates heap buffer; caller frees). */
static MCPTitleListType *fetchUsbTitleList(int mcpHandle, uint32_t *outCount) {
    *outCount = 0;
    int32_t totalCount = MCP_TitleCount(mcpHandle);
    uint32_t cap = (totalCount > 0) ? (uint32_t)totalCount + 32 : 512;
    if (cap > MAX_USB_TITLES) cap = MAX_USB_TITLES;

    uint32_t bufBytes = cap * (uint32_t)sizeof(MCPTitleListType);
    MCPTitleListType *list = (MCPTitleListType *)malloc(bufBytes);
    if (!list) {
        return NULL;
    }
    memset(list, 0, bufBytes);

    uint32_t found = 0;
    MCPError err = MCP_TitleListByDeviceType(mcpHandle, MCP_DEVICE_TYPE_USB, &found, list, bufBytes);
    if (err < 0) {
        free(list);
        return NULL;
    }
    if (found > cap) found = cap;
    *outCount = found;
    return list;
}

static void collectAndReportStorage(
    FSAClientHandle fsa,
    int mcpHandle,
    const Manifest *m,
    const char *usbPath,
    const char *trigger,
    const char *triggerLabel
) {
    const char *srv = m->server_name[0] ? m->server_name : "server";
    uiSetTask(&gUi, "STORAGE TELEMETRY", "Scanning Wii U USB & SD Storage", "Reading capacities and installed USB titles...", UI_TONE_INFO);
    uiSetIndeterminate(&gUi, "Querying CafeOS MCP...");
    uiPresent(&gUi);

    uint64_t usbTotal = getDeviceTotalBytes(fsa, usbPath);
    uint64_t usbFree  = getDeviceFreeBytes(fsa, usbPath);
    uint64_t sdTotal  = getDeviceTotalBytes(fsa, SD_FSA_PATH);
    uint64_t sdFree   = getDeviceFreeBytes(fsa, SD_FSA_PATH);
    uiSetStorage(&gUi, usbTotal, usbFree, sdTotal, sdFree, -1);
    uiPresent(&gUi);

    StrBuf sb;
    if (!sbInit(&sb, 16384)) {
        uiAddLog(&gUi, UI_TONE_WARN, "WARN", "Out of memory building storage report");
        uiPresent(&gUi);
        return;
    }

    char escTrigger[48];
    char escLabel[240];
    jsonEscape(trigger ? trigger : "scan", escTrigger, sizeof(escTrigger));
    jsonEscape(triggerLabel ? triggerLabel : "", escLabel, sizeof(escLabel));

    sbAppendf(
        &sb,
        "{\"trigger\":\"%s\",\"trigger_label\":\"%s\","
        "\"usb_total_bytes\":%llu,\"usb_free_bytes\":%llu,"
        "\"sd_total_bytes\":%llu,\"sd_free_bytes\":%llu,\"titles\":[",
        escTrigger, escLabel,
        (unsigned long long)usbTotal, (unsigned long long)usbFree,
        (unsigned long long)sdTotal, (unsigned long long)sdFree
    );

    uint32_t reportedTitles = 0;
    if (mcpHandle >= 0 && usbPath != NULL) {
        uint32_t usbCount = 0;
        MCPTitleListType *list = fetchUsbTitleList(mcpHandle, &usbCount);
        if (list) {
            for (uint32_t i = 0; i < usbCount; i++) {
                MCPTitleListType *t = &list[i];
                if (!isAllowedTitleId(t->titleId)) {
                    continue;
                }
                char safePath[64];
                memcpy(safePath, t->path, sizeof(t->path));
                safePath[sizeof(t->path)] = '\0';
                if (!isUsbTitlePath(safePath)) {
                    continue;
                }

                uint64_t dirSz = 0;
                if (FSAGetDirSize(fsa, safePath, &dirSz) != FS_ERROR_OK) {
                    dirSz = 0;
                }

                char escPath[128];
                jsonEscape(safePath, escPath, sizeof(escPath));
                if (reportedTitles > 0) {
                    sbAppendf(&sb, ",");
                }
                sbAppendf(
                    &sb,
                    "{\"title_id\":\"%016llX\",\"path\":\"%s\",\"app_type\":%u,\"version\":%u,\"size_bytes\":%llu}",
                    (unsigned long long)t->titleId,
                    escPath,
                    (unsigned int)t->appType,
                    (unsigned int)t->titleVersion,
                    (unsigned long long)dirSz
                );
                reportedTitles++;

                if ((i % 12) == 0 && usbCount > 0) {
                    int pct = (int)(((i + 1) * 90ULL) / usbCount);
                    char pctStr[16], detailStr[48];
                    snprintf(pctStr, sizeof(pctStr), "%d%%", pct);
                    snprintf(detailStr, sizeof(detailStr), "Measured %u / %u USB entries", (unsigned int)(i + 1), (unsigned int)usbCount);
                    uiSetProgress(&gUi, pct, pctStr, detailStr);
                    uiPresent(&gUi);
                }
            }
            free(list);
        }
    }

    sbAppendf(&sb, "]}");

    uiSetStorage(&gUi, usbTotal, usbFree, sdTotal, sdFree, (int)reportedTitles);
    char syncMsg[96];
    snprintf(syncMsg, sizeof(syncMsg), "Sending %u USB titles to %s...", (unsigned int)reportedTitles, srv);
    uiSetTask(&gUi, "STORAGE TELEMETRY", "Syncing Storage Snapshot", syncMsg, UI_TONE_INFO);
    uiSetProgress(&gUi, 95, "95%", syncMsg);
    uiPresent(&gUi);

    if (postJsonToServer(m, "/api/storage/report", sb.data, sb.len)) {
        uiSetProgress(&gUi, 100, "100%", "Storage report synced");
        uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "Synced %u USB titles & capacities to %s", (unsigned int)reportedTitles, srv);
    } else {
        uiAddLog(&gUi, UI_TONE_WARN, "WARN", "Could not reach %s for storage report", srv);
    }
    uiPresent(&gUi);
    sbFree(&sb);
}

static int runUninstallBatch(FSAClientHandle fsa, int mcpHandle, const Manifest *m, const char *usbPath, bool stayInSyncMode) {
    uiSetMode(&gUi, "USB UNINSTALL", UI_TONE_WARN);
    uiSetFooter(&gUi, "[B] Cancel remaining after current", "Saves Always Preserved");

    uint32_t liveCount = 0;
    MCPTitleListType *liveList = fetchUsbTitleList(mcpHandle, &liveCount);
    if (!liveList) {
        uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
        uiSetTask(&gUi, "UNINSTALL FAILED", "Unable to read USB title list", "MCP_TitleListByDeviceType returned an error", UI_TONE_ERROR);
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Could not read installed USB titles from MCP");
        uiClearProgress(&gUi);
        uiPresent(&gUi);
        if (!stayInSyncMode) {
            uiWaitSecondsOrExit(&gUi, 5, "Menu in");
        }
        return 0;
    }

    int succeeded = 0;
    int failed = 0;
    char lastLabel[160] = "";

    for (int i = 0; i < m->uninstall_count && uiProcIsRunning(); i++) {
        if (uiPollCancelRequested(&gUi)) {
            break;
        }
        const UninstallJob *u = &m->uninstalls[i];
        char stepBuf[48];
        snprintf(stepBuf, sizeof(stepBuf), "UNINSTALL %d OF %d", i + 1, m->uninstall_count);
        uiSetTask(&gUi, stepBuf, u->name, "Verifying USB title target (saves preserved)...", UI_TONE_WARN);
        uiSetIndeterminate(&gUi, "Removing USB title...");
        uiPresent(&gUi);

        if (!isAllowedTitleId(u->title_id) || !isUsbTitlePath(u->path)) {
            uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Refused non-allowlisted target: %s", u->name);
            failed++;
            continue;
        }

        char verifiedPath[64] = "";
        for (uint32_t k = 0; k < liveCount; k++) {
            if (liveList[k].titleId == u->title_id) {
                char candidate[64];
                memcpy(candidate, liveList[k].path, sizeof(liveList[k].path));
                candidate[sizeof(liveList[k].path)] = '\0';
                if (isUsbTitlePath(candidate)) {
                    copyBounded(verifiedPath, sizeof(verifiedPath), candidate);
                    break;
                }
            }
        }
        if (!verifiedPath[0]) {
            uiAddLog(&gUi, UI_TONE_WARN, "WARN", "Skipped %s (not found on USB drive)", u->name);
            failed++;
            continue;
        }

        MCPInstallTitleInfo info __attribute__((__aligned__(0x40)));
        memset(&info, 0, sizeof(info));
        McpCallbackData cbData;
        glueMcpCallback(&info, &cbData);

        uiSetTask(&gUi, stepBuf, u->name, "Uninstalling title binaries from USB...", UI_TONE_WARN);
        uiPresent(&gUi);

        MCPError err = MCP_UninstallTitleAsync(mcpHandle, verifiedPath, &info);
        if (err != 0) {
            uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Start uninstall failed (0x%08X): %s", (uint32_t)err, u->name);
            failed++;
            continue;
        }

        while (cbData.processing) {
            uiPollCancelRequested(&gUi);
            uiSetIndeterminate(&gUi, "Removing from USB HDD...");
            uiPresent(&gUi);
            OSSleepTicks(OSMillisecondsToTicks(180));
        }

        if (cbData.err != 0) {
            uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Uninstall failed (0x%08X): %s", (uint32_t)cbData.err, u->name);
            failed++;
            continue;
        }

        uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "Uninstalled %s (save data preserved)", u->name);
        if (!lastLabel[0]) {
            copyBounded(lastLabel, sizeof(lastLabel), u->name);
        }
        succeeded++;
        refreshStorageCards(fsa, usbPath, -1);
        uiPresent(&gUi);
    }

    free(liveList);

    char summary[160];
    if (m->trigger_label[0]) {
        copyBounded(summary, sizeof(summary), m->trigger_label);
    } else if (succeeded == 1 && lastLabel[0]) {
        snprintf(summary, sizeof(summary), "Uninstalled %s", lastLabel);
    } else {
        snprintf(summary, sizeof(summary), "Uninstalled %d title(s) from USB", succeeded);
    }
    collectAndReportStorage(fsa, mcpHandle, m, usbPath, "uninstall", summary);

    char doneStatus[96];
    snprintf(doneStatus, sizeof(doneStatus), "Uninstalled: %d  |  Failed: %d", succeeded, failed);
    uiSetMode(&gUi, failed > 0 ? "FINISHED" : "COMPLETE", failed > 0 ? UI_TONE_WARN : UI_TONE_SUCCESS);
    uiSetTask(&gUi, "SESSION COMPLETE", "USB Uninstall Complete", doneStatus, failed > 0 ? UI_TONE_WARN : UI_TONE_SUCCESS);
    uiSetProgress(&gUi, 100, "100%", stayInSyncMode ? "Returning to Keep-Awake Sync" : "Returning to Wii U Menu");
    gUi.cancel_requested = false;
    uiPresent(&gUi);
    if (!stayInSyncMode) {
        uiWaitSecondsOrExit(&gUi, failed > 0 ? 4 : 2, "Menu in");
    }
    return succeeded;
}

/* Executes a single manifest (scan, uninstall, or install). Returns count of titles processed. */
static int executeManifest(FSAClientHandle fsa, const char *usbPath, int usbTarget, const Manifest *manifest, bool stayInSyncMode) {
    if (manifest->server_name[0]) {
        uiSetHeaderServer(&gUi, manifest->server_name);
    }

    if (strcmp(manifest->mode, "scan") == 0) {
        uiSetMode(&gUi, "STORAGE SCAN", UI_TONE_INFO);
        uiSetFooter(&gUi, "Reading Wii U USB HDD & SD card...", "USB-Only Guard: ON");
        int mcpHandle = MCP_Open();
        const char *lbl = manifest->trigger_label[0] ? manifest->trigger_label : "Manual storage scan";
        collectAndReportStorage(fsa, mcpHandle, manifest, usbPath, "scan", lbl);
        if (mcpHandle >= 0) {
            MCP_Close(mcpHandle);
        }
        unlink(MANIFEST_PATH);
        uiSetMode(&gUi, "COMPLETE", UI_TONE_SUCCESS);
        uiSetTask(&gUi, "SCAN COMPLETE", "Wii U Storage Synced", stayInSyncMode ? "Resuming Keep-Awake Sync..." : "Returning to Wii U Menu...", UI_TONE_SUCCESS);
        uiSetProgress(&gUi, 100, "100%", "All metrics sent");
        uiPresent(&gUi);
        if (!stayInSyncMode) {
            uiWaitSecondsOrExit(&gUi, 2, "Menu in");
        }
        return 1;
    }

    if (strcmp(manifest->mode, "uninstall") == 0) {
        if (usbTarget == 0) {
            uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
            uiSetTask(&gUi, "NO USB DRIVE", "No USB storage detected", "Refusing to uninstall without a Wii U USB drive", UI_TONE_ERROR);
            uiClearProgress(&gUi);
            uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "No USB drive found at /vol/storage_usb01");
            unlink(MANIFEST_PATH);
            uiPresent(&gUi);
            if (!stayInSyncMode) {
                uiWaitSecondsOrExit(&gUi, 4, "Menu in");
            }
            return 0;
        }
        int mcpHandle = MCP_Open();
        if (mcpHandle < 0) {
            uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
            uiSetTask(&gUi, "MCP ERROR", "MCP_Open failed", "Could not connect to Wii U package manager", UI_TONE_ERROR);
            uiClearProgress(&gUi);
            unlink(MANIFEST_PATH);
            uiPresent(&gUi);
            if (!stayInSyncMode) {
                uiWaitSecondsOrExit(&gUi, 4, "Menu in");
            }
            return 0;
        }
        int done = runUninstallBatch(fsa, mcpHandle, manifest, usbPath, stayInSyncMode);
        MCP_Close(mcpHandle);
        unlink(MANIFEST_PATH);
        return done;
    }

    /* mode=install: bind-mount SD to /vol/app_sd only during install */
    bool sdMounted = false;
    if (FSAMount(fsa, SD_FSA_PATH, "/vol/app_sd", FSA_MOUNT_FLAG_BIND_MOUNT, NULL, 0) == FS_ERROR_OK) {
        sdMounted = true;
    } else if (!fsaDirExists(fsa, "/vol/app_sd")) {
        uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
        uiSetTask(&gUi, "SD CARD ERROR", "Failed to mount SD card", "Could not bind-mount SD to /vol/app_sd", UI_TONE_ERROR);
        uiClearProgress(&gUi);
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Bind-mount SD -> /vol/app_sd failed");
        unlink(MANIFEST_PATH);
        uiPresent(&gUi);
        if (!stayInSyncMode) {
            uiWaitSecondsOrExit(&gUi, 5, "Menu in");
        }
        return 0;
    }

    uiSetMode(&gUi, "USB INSTALL", UI_TONE_INFO);
    uiSetFooter(&gUi, "[B] Cancel remaining after current", "USB-Only Guard: ON");
    unlink(RESULT_PATH);

    int succeeded = 0;
    int failed = 0;

    if (usbTarget == 0) {
        const char *noUsbErr = "No USB drive detected - refusing to install to internal NAND";
        uiSetMode(&gUi, "NO USB DRIVE", UI_TONE_ERROR);
        uiSetTask(&gUi, "USB SAFETY GUARD", "No USB drive detected", "Refusing to install to internal NAND (mlc)", UI_TONE_ERROR);
        uiClearProgress(&gUi);
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Plug in a Wii U-formatted USB drive and retry");
        for (int i = 0; i < manifest->job_count; i++) {
            const InstallJob *j = &manifest->jobs[i];
            appendResultFile(j->job_id, j->folder, "failed", noUsbErr);
            reportToServer(manifest, j->job_id, j->folder, "failed", 0, 0, 0, noUsbErr);
        }
        unlink(MANIFEST_PATH);
        uiPresent(&gUi);
        if (!stayInSyncMode) {
            uiWaitSecondsOrExit(&gUi, 5, "Menu in");
        }
    } else {
        uint64_t usbFree = getDeviceFreeBytes(fsa, usbPath);
        uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "USB drive ready (%s) - %d title(s) queued", usbPath, manifest->job_count);
        uiPresent(&gUi);

        int mcpHandle = MCP_Open();
        if (mcpHandle < 0) {
            const char *mcpErr = "Failed to open MCP handle";
            uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
            uiSetTask(&gUi, "MCP ERROR", "MCP_Open failed", "Could not initialize Wii U installer service", UI_TONE_ERROR);
            uiClearProgress(&gUi);
            for (int i = 0; i < manifest->job_count; i++) {
                const InstallJob *j = &manifest->jobs[i];
                appendResultFile(j->job_id, j->folder, "failed", mcpErr);
                reportToServer(manifest, j->job_id, j->folder, "failed", 0, 0, usbFree, mcpErr);
            }
            unlink(MANIFEST_PATH);
            uiPresent(&gUi);
            if (!stayInSyncMode) {
                uiWaitSecondsOrExit(&gUi, 5, "Menu in");
            }
        } else {
            char firstInstalledName[160] = "";

            for (int i = 0; i < manifest->job_count && uiProcIsRunning(); i++) {
                if (uiPollCancelRequested(&gUi)) {
                    break;
                }

                const InstallJob *j = &manifest->jobs[i];
                char mcpPath[512];
                char posixPath[512];
                char stepBuf[48];
                snprintf(mcpPath, sizeof(mcpPath), "%s/%s", MCP_SD_INSTALL_ROOT, j->folder);
                snprintf(posixPath, sizeof(posixPath), "%s/%s", SD_POSIX_INSTALL_DIR, j->folder);
                snprintf(stepBuf, sizeof(stepBuf), "TITLE %d OF %d", i + 1, manifest->job_count);

                uiSetTask(&gUi, stepBuf, j->name, "Preparing install (verifying ticket & title.tmd)...", UI_TONE_INFO);
                uiSetIndeterminate(&gUi, "Checking WUP package on SD...");
                uiPresent(&gUi);

                uint64_t pkgSize = posixDirSize(posixPath);
                usbFree = getDeviceFreeBytes(fsa, usbPath);
                if (pkgSize > 0 && usbFree > 0 && usbFree < pkgSize + (32ULL * 1024 * 1024)) {
                    char errBuf[192];
                    snprintf(errBuf, sizeof(errBuf), "Not enough USB free space (need %.1f MB, have %.1f MB)",
                             (double)pkgSize / (1024.0 * 1024.0), (double)usbFree / (1024.0 * 1024.0));
                    uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "%s", errBuf);
                    appendResultFile(j->job_id, j->folder, "failed", errBuf);
                    reportToServer(manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                    failed++;
                    continue;
                }

                MCPInstallTitleInfo info __attribute__((__aligned__(0x40)));
                memset(&info, 0, sizeof(info));

                MCPError err = MCP_InstallGetInfo(mcpHandle, mcpPath, (MCPInstallInfo *)&info);
                if (err != 0) {
                    char errBuf[192];
                    const char *desc = describeMCPError((uint32_t)err);
                    if (desc) {
                        copyBounded(errBuf, sizeof(errBuf), desc);
                    } else {
                        snprintf(errBuf, sizeof(errBuf), "MCP_InstallGetInfo failed: 0x%08X", (uint32_t)err);
                    }
                    uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "%s", errBuf);
                    appendResultFile(j->job_id, j->folder, "failed", errBuf);
                    reportToServer(manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                    failed++;
                    continue;
                }

                uint32_t tidHigh = ((uint32_t *)&info)[0];
                if (!isAllowedTitleHigh(tidHigh)) {
                    char errBuf[160];
                    snprintf(errBuf, sizeof(errBuf), "Refusing to auto-install non-game title type 0x%08X", tidHigh);
                    uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "%s", errBuf);
                    appendResultFile(j->job_id, j->folder, "failed", errBuf);
                    reportToServer(manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                    failed++;
                    continue;
                }

                err = MCP_InstallSetTargetDevice(mcpHandle, MCP_INSTALL_TARGET_USB);
                if (err == 0) {
                    err = MCP_InstallSetTargetUsb(mcpHandle, usbTarget);
                }
                if (err != 0) {
                    char errBuf[160];
                    snprintf(errBuf, sizeof(errBuf), "Failed to select USB drive target (0x%08X)", (uint32_t)err);
                    uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "%s", errBuf);
                    appendResultFile(j->job_id, j->folder, "failed", errBuf);
                    reportToServer(manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                    failed++;
                    continue;
                }

                McpCallbackData cbData;
                glueMcpCallback(&info, &cbData);

                char pkgHuman[32];
                formatHumanBytes(pkgSize, pkgHuman, sizeof(pkgHuman));
                uiSetTask(&gUi, stepBuf, j->name, "Installing to USB storage...", UI_TONE_INFO);
                uiSetProgress(&gUi, 0, "0%", pkgHuman);
                uiPresent(&gUi);

                reportToServer(manifest, j->job_id, j->folder, "installing", 0, pkgSize, usbFree, "");
                err = MCP_InstallTitleAsync(mcpHandle, mcpPath, &info);
                if (err != 0) {
                    char errBuf[160];
                    snprintf(errBuf, sizeof(errBuf), "MCP_InstallTitleAsync start failed: 0x%08X", (uint32_t)err);
                    uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "%s", errBuf);
                    appendResultFile(j->job_id, j->folder, "failed", errBuf);
                    reportToServer(manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                    failed++;
                    continue;
                }

                MCPInstallProgress prog __attribute__((__aligned__(0x40)));
                OSTime startTime = OSGetSystemTime();
                OSTime lastReport = 0;
                OSTime lastDraw = 0;
                int lastPct = -1;

                while (cbData.processing) {
                    uiPollCancelRequested(&gUi);

                    OSTime now = OSGetSystemTime();
                    memset(&prog, 0, sizeof(prog));
                    if (MCP_InstallGetProgress(mcpHandle, &prog) == 0 && prog.inProgress == 1 && prog.sizeTotal > 0) {
                        int pct = (int)((prog.sizeProgress * 100ULL) / prog.sizeTotal);
                        if (pct > 100) pct = 100;

                        if (pct != lastPct || OSTicksToMilliseconds(now - lastDraw) >= 250) {
                            lastPct = pct;
                            lastDraw = now;
                            char doneStr[24], totStr[24], pctStr[16], rightStr[64];
                            formatHumanBytes(prog.sizeProgress, doneStr, sizeof(doneStr));
                            formatHumanBytes(prog.sizeTotal, totStr, sizeof(totStr));
                            snprintf(pctStr, sizeof(pctStr), "%d%%", pct);

                            uint64_t elapsedMs = (uint64_t)OSTicksToMilliseconds(now - startTime);
                            if (elapsedMs >= 1000 && prog.sizeProgress > 0) {
                                double mbps = ((double)prog.sizeProgress / (1024.0 * 1024.0)) / ((double)elapsedMs / 1000.0);
                                snprintf(rightStr, sizeof(rightStr), "%s / %s  (%.1f MB/s)", doneStr, totStr, mbps);
                            } else {
                                snprintf(rightStr, sizeof(rightStr), "%s / %s", doneStr, totStr);
                            }
                            uiSetProgress(&gUi, pct, pctStr, rightStr);
                            uiPresent(&gUi);
                        }

                        if (lastReport == 0 || OSTicksToMilliseconds(now - lastReport) >= 1500) {
                            lastReport = now;
                            reportToServer(manifest, j->job_id, j->folder, "installing", prog.sizeProgress, prog.sizeTotal, usbFree, "");
                        }
                    } else if (OSTicksToMilliseconds(now - lastDraw) >= 250) {
                        lastDraw = now;
                        uiSetIndeterminate(&gUi, "Installing via CafeOS MCP...");
                        uiPresent(&gUi);
                    }
                    OSSleepTicks(OSMillisecondsToTicks(150));
                }

                if (cbData.err != 0) {
                    char errBuf[220];
                    const char *desc = describeMCPError((uint32_t)cbData.err);
                    if (desc) {
                        copyBounded(errBuf, sizeof(errBuf), desc);
                    } else {
                        snprintf(errBuf, sizeof(errBuf), "Install error 0x%08X", (uint32_t)cbData.err);
                    }
                    uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "%s: %s", j->name, errBuf);
                    appendResultFile(j->job_id, j->folder, "failed", errBuf);
                    usbFree = getDeviceFreeBytes(fsa, usbPath);
                    refreshStorageCards(fsa, usbPath, -1);
                    reportToServer(manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                    uiPresent(&gUi);
                    failed++;
                    continue;
                }

                uiSetProgress(&gUi, 100, "100%", "Install verified on USB!");
                uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "Installed %s to USB", j->name);
                if (manifest->delete_sd) {
                    uiSetTask(&gUi, stepBuf, j->name, "Cleaning staged SD folder...", UI_TONE_INFO);
                    uiPresent(&gUi);
                    removeDirRecursive(posixPath);
                }
                usbFree = getDeviceFreeBytes(fsa, usbPath);
                refreshStorageCards(fsa, usbPath, -1);
                appendResultFile(j->job_id, j->folder, "installed", "");
                reportToServer(manifest, j->job_id, j->folder, "installed", pkgSize, pkgSize, usbFree, "");
                if (!firstInstalledName[0]) {
                    copyBounded(firstInstalledName, sizeof(firstInstalledName), j->name);
                }
                succeeded++;
                uiPresent(&gUi);
            }

            char summary[160];
            if (succeeded == 1 && firstInstalledName[0]) {
                snprintf(summary, sizeof(summary), "Installed %s", firstInstalledName);
            } else if (succeeded > 1) {
                snprintf(summary, sizeof(summary), "Installed %d titles", succeeded);
            } else {
                copyBounded(summary, sizeof(summary), "Post-install storage check");
            }
            collectAndReportStorage(fsa, mcpHandle, manifest, usbPath, "install", summary);

            MCP_Close(mcpHandle);
            unlink(MANIFEST_PATH);

            char doneStatus[96];
            if (gUi.cancel_requested) {
                snprintf(doneStatus, sizeof(doneStatus), "Stopped early - Installed: %d  |  Failed: %d", succeeded, failed);
            } else {
                snprintf(doneStatus, sizeof(doneStatus), "Installed: %d  |  Failed: %d", succeeded, failed);
            }
            uiSetMode(&gUi, failed > 0 ? "FINISHED" : "COMPLETE", failed > 0 ? UI_TONE_WARN : UI_TONE_SUCCESS);
            uiSetTask(&gUi, "SESSION COMPLETE", "USB Installation Complete", doneStatus, failed > 0 ? UI_TONE_WARN : UI_TONE_SUCCESS);
            uiSetProgress(&gUi, 100, "100%", stayInSyncMode ? "Back to Keep-Awake Sync" : "Returning to Wii U Menu");
            gUi.cancel_requested = false;
            uiPresent(&gUi);
            if (!stayInSyncMode) {
                uiWaitSecondsOrExit(&gUi, failed > 0 ? 5 : 2, "Menu in");
            }
        }
    }

    if (sdMounted) {
        FSAUnmount(fsa, "/vol/app_sd", FSA_UNMOUNT_FLAG_BIND_MOUNT);
    }
    return succeeded;
}

/* ==================== Async Core-2 SD Writer (0x40-aligned 256 KiB DMA) ==================== */

static bool writeAllFd(int fd, const uint8_t *buf, size_t len) {
    size_t off = 0;
    while (off < len) {
        ssize_t n = write(fd, buf + off, len - off);
        if (n < 0) {
            if (errno == EINTR) continue;
            return false;
        }
        if (n == 0) {
            return false;
        }
        off += (size_t)n;
    }
    return true;
}

static bool sdWriterAlloc() {
    memset(&gSdWriter, 0, sizeof(gSdWriter));
    gSdWriter.fileFd = -1;
    for (int i = 0; i < SD_RING_SLOTS; i++) {
        uint8_t *p = (uint8_t *)MEMAllocFromDefaultHeapEx(SD_CHUNK_SIZE, 0x40);
        if (!p) {
            break;
        }
        gSdWriter.slots[gSdWriter.slotCount++] = p;
    }
    if (gSdWriter.slotCount == 0) {
        return false;
    }
    if (gSdWriter.slotCount >= 2) {
        gSdWriter.stackBase = (uint8_t *)MEMAllocFromDefaultHeapEx(SD_WRITER_STACK_SIZE, 0x40);
    }
    return true;
}

static void sdWriterFree() {
    for (int i = 0; i < gSdWriter.slotCount; i++) {
        if (gSdWriter.slots[i]) {
            MEMFreeToDefaultHeap(gSdWriter.slots[i]);
            gSdWriter.slots[i] = NULL;
        }
    }
    gSdWriter.slotCount = 0;
    if (gSdWriter.stackBase) {
        MEMFreeToDefaultHeap(gSdWriter.stackBase);
        gSdWriter.stackBase = NULL;
    }
    gSdWriter.fileFd = -1;
    gSdWriter.active = false;
}

static int sdWriterThreadMain(int argc, const char **argv) {
    (void)argc;
    (void)argv;
    while (true) {
        OSMessage msg;
        OSReceiveMessage(&gSdWriter.workQ, &msg, OS_MESSAGE_FLAGS_BLOCKING);
        uint8_t *buf = (uint8_t *)msg.message;
        uint32_t len = msg.args[0];
        if (!buf) {
            break; /* Stop sentinel */
        }
        if (!gSdWriter.writeError && len > 0) {
            if (!writeAllFd(gSdWriter.fileFd, buf, (size_t)len)) {
                gSdWriter.writeError = true;
            }
        }
        OSMessage retMsg;
        memset(&retMsg, 0, sizeof(retMsg));
        retMsg.message = buf;
        OSSendMessage(&gSdWriter.freeQ, &retMsg, OS_MESSAGE_FLAGS_BLOCKING);
    }
    return 0;
}

static bool sdWriterStart(int fileFd) {
    gSdWriter.fileFd = fileFd;
    gSdWriter.writeError = false;
    gSdWriter.active = false;
    if (gSdWriter.slotCount < 2 || !gSdWriter.stackBase) {
        return false;
    }
    OSInitMessageQueue(&gSdWriter.workQ, gSdWriter.workMsgs, SD_RING_SLOTS + 2);
    OSInitMessageQueue(&gSdWriter.freeQ, gSdWriter.freeMsgs, SD_RING_SLOTS + 2);
    for (int i = 0; i < gSdWriter.slotCount; i++) {
        OSMessage msg;
        memset(&msg, 0, sizeof(msg));
        msg.message = gSdWriter.slots[i];
        OSSendMessage(&gSdWriter.freeQ, &msg, OS_MESSAGE_FLAGS_NONE);
    }
    if (!OSCreateThread(
            &gSdWriter.thread,
            sdWriterThreadMain,
            0,
            NULL,
            gSdWriter.stackBase + SD_WRITER_STACK_SIZE,
            SD_WRITER_STACK_SIZE,
            16,
            OS_THREAD_ATTRIB_AFFINITY_CPU2
        )) {
        return false;
    }
    OSResumeThread(&gSdWriter.thread);
    gSdWriter.active = true;
    return true;
}

static void sdWriterStop() {
    if (!gSdWriter.active) {
        return;
    }
    OSMessage sentinel;
    memset(&sentinel, 0, sizeof(sentinel));
    OSSendMessage(&gSdWriter.workQ, &sentinel, OS_MESSAGE_FLAGS_BLOCKING);
    OSJoinThread(&gSdWriter.thread, NULL);
    gSdWriter.active = false;
}

/* ==================== Direct HTTP Pull (Bypasses ftpiiu_plugin) ==================== */

/* Downloads one WUP file over LAN HTTP with byte-exact Range resume, 0x40-aligned 256 KiB
 * Core-2 async SD writes, and CafeOS TCP window scaling.
 * Returns: 1 = complete, 0 = network/retryable error, -1 = user cancelled, -2 = fatal disk/server error */
static int pullSingleFileHTTP(
    const ServerConfig *sc,
    int64_t jobId,
    const char *titleName,
    const char *relPath,
    const char *destPath,
    uint64_t expectedSize,
    int fileIdx,
    int filesTotal,
    uint64_t baseBytesDone,
    uint64_t jobTotalBytes,
    bool *screenStandby,
    OSTime jobStartTime,
    uint64_t *jobTransferredThisRun,
    OSTime *speedAnchorTime,
    uint64_t *speedAnchorBytes,
    uint64_t *smoothSpeedBPS,
    OSTime *lastUiDraw,
    OSTime *lastServerPost
) {
    uint64_t existingSize = 0;
    struct stat st;
    if (stat(destPath, &st) == 0 && S_ISREG(st.st_mode)) {
        if ((uint64_t)st.st_size == expectedSize) {
            return 1; /* Already verified on SD! */
        }
        if ((uint64_t)st.st_size < expectedSize) {
            existingSize = (uint64_t)st.st_size;
        } else {
            unlink(destPath);
        }
    }

    mkdirsForFile(destPath);

    char encPath[384];
    urlEncodeQuery(relPath, encPath, sizeof(encPath));

    int fd = connectNonBlockingEx(sc->host, sc->port, 5, true);
    if (fd < 0) {
        return 0;
    }

    char req[768];
    int reqLen = 0;
    if (existingSize > 0) {
        reqLen = snprintf(
            req, sizeof(req),
            "GET /api/sync/jobs/%lld/file?path=%s HTTP/1.1\r\n"
            "Host: %s:%d\r\n"
            "Range: bytes=%llu-\r\n"
            "Connection: close\r\n\r\n",
            (long long)jobId, encPath, sc->host, sc->port, (unsigned long long)existingSize
        );
    } else {
        reqLen = snprintf(
            req, sizeof(req),
            "GET /api/sync/jobs/%lld/file?path=%s HTTP/1.1\r\n"
            "Host: %s:%d\r\n"
            "Connection: close\r\n\r\n",
            (long long)jobId, encPath, sc->host, sc->port
        );
    }
    if (reqLen <= 0 || reqLen >= (int)sizeof(req) || !sendAllNonBlocking(fd, req, (size_t)reqLen)) {
        close(fd);
        return 0;
    }

    int status = 0;
    int64_t contentLen = -1;
    size_t leftoverLen = 0;
    if (!parseHttpHeaders(fd, 10, &status, &contentLen, gHttpLeftoverBuf, sizeof(gHttpLeftoverBuf), &leftoverLen)) {
        close(fd);
        return 0;
    }

    if (status == 409) {
        /* Job cancelled on server */
        close(fd);
        return -1;
    }
    if (status != 200 && status != 206) {
        close(fd);
        return (status == 404 || status == 403 || status == 400) ? -2 : 0;
    }

    uint64_t received = 0;
    int openFlags = O_WRONLY | O_CREAT;
    if (status == 206 && existingSize > 0) {
        openFlags |= O_APPEND;
        received = existingSize;
    } else {
        openFlags |= O_TRUNC;
        received = 0;
    }
    int fileFd = open(destPath, openFlags, 0666);
    if (fileFd < 0) {
        close(fd);
        return -2;
    }

    /* Use Core-2 async writer for files larger than one 256 KiB chunk; sync single-buffer for small metadata files */
    bool useAsync = (expectedSize - received > SD_CHUNK_SIZE) && sdWriterStart(fileFd);
    uint8_t *curBuf = NULL;
    size_t curUsed = 0;
    if (useAsync) {
        OSMessage msg;
        OSReceiveMessage(&gSdWriter.freeQ, &msg, OS_MESSAGE_FLAGS_BLOCKING);
        curBuf = (uint8_t *)msg.message;
    } else {
        curBuf = gSdWriter.slots[0];
    }

    int result = 1;

    /* Copy any body bytes already received alongside HTTP headers into aligned chunk buffer */
    if (leftoverLen > 0 && received < expectedSize) {
        if (leftoverLen > expectedSize - received) {
            leftoverLen = (size_t)(expectedSize - received);
        }
        memcpy(curBuf, gHttpLeftoverBuf, leftoverLen);
        curUsed = leftoverLen;
        received += leftoverLen;
        *jobTransferredThisRun += leftoverLen;
    }

    OSTime lastBtnPoll = 0;
    while (received < expectedSize) {
        if (useAsync && gSdWriter.writeError) {
            result = -2;
            break;
        }
        if (!uiProcIsRunning()) {
            result = -1;
            break;
        }

        OSTime now = OSGetSystemTime();
        if (OSTicksToMilliseconds(now - lastBtnPoll) >= 150) {
            lastBtnPoll = now;
            uint32_t btns = uiPollButtons();
            if (btns != 0) {
                if (*screenStandby) {
                    uiSetGamePadStandby(false);
                    *screenStandby = false;
                } else if (btns & VPAD_BUTTON_B) {
                    result = -1;
                    break;
                } else if (btns & VPAD_BUTTON_Y) {
                    *screenStandby = true;
                    uiAddLog(&gUi, UI_TONE_INFO, "INFO", "GamePad screen standby ON (press any button to wake)");
                    uiPresent(&gUi);
                    uiSetGamePadStandby(true);
                }
            }
        }

        size_t want = SD_CHUNK_SIZE - curUsed;
        if (expectedSize - received < want) {
            want = (size_t)(expectedSize - received);
        }
        ssize_t n = recvFast(fd, curBuf + curUsed, want, 15);
        if (n == -3) continue;
        if (n <= 0) {
            result = 0; /* Timeout or disconnect -> flush partial & resume cleanly with Range */
            break;
        }

        curUsed += (size_t)n;
        received += (size_t)n;
        *jobTransferredThisRun += (size_t)n;

        /* Flush only on full 256 KiB aligned boundary (exact zero-copy WUT DMA size) */
        if (curUsed == SD_CHUNK_SIZE) {
            if (useAsync) {
                OSMessage wmsg;
                memset(&wmsg, 0, sizeof(wmsg));
                wmsg.message = curBuf;
                wmsg.args[0] = (uint32_t)curUsed;
                OSSendMessage(&gSdWriter.workQ, &wmsg, OS_MESSAGE_FLAGS_BLOCKING);
                curUsed = 0;
                curBuf = NULL;

                if (received < expectedSize) {
                    OSMessage fmsg;
                    OSReceiveMessage(&gSdWriter.freeQ, &fmsg, OS_MESSAGE_FLAGS_BLOCKING);
                    curBuf = (uint8_t *)fmsg.message;
                }
                if (gSdWriter.writeError) {
                    result = -2;
                    break;
                }
            } else {
                if (!writeAllFd(fileFd, curBuf, curUsed)) {
                    result = -2;
                    break;
                }
                curUsed = 0;
            }
        }

        now = OSGetSystemTime();
        uint64_t anchorMs = (uint64_t)OSTicksToMilliseconds(now - *speedAnchorTime);
        if (anchorMs >= 2000) {
            uint64_t deltaBytes = *jobTransferredThisRun - *speedAnchorBytes;
            uint64_t instBPS = (deltaBytes * 1000ULL) / anchorMs;
            if (*smoothSpeedBPS == 0) {
                *smoothSpeedBPS = instBPS;
            } else {
                *smoothSpeedBPS = (*smoothSpeedBPS * 6ULL + instBPS * 4ULL) / 10ULL;
            }
            *speedAnchorTime = now;
            *speedAnchorBytes = *jobTransferredThisRun;
        }

        uint64_t speedBPS = *smoothSpeedBPS;
        if (speedBPS == 0) {
            uint64_t elapsedMs = (uint64_t)OSTicksToMilliseconds(now - jobStartTime);
            if (elapsedMs >= 500) {
                speedBPS = (*jobTransferredThisRun * 1000ULL) / elapsedMs;
            }
        }

        uint64_t totalDone = baseBytesDone + received;
        if (totalDone > jobTotalBytes) totalDone = jobTotalBytes;

        if (!(*screenStandby) && OSTicksToMilliseconds(now - *lastUiDraw) >= 1000) {
            *lastUiDraw = now;
            int pct = jobTotalBytes > 0 ? (int)((totalDone * 100ULL) / jobTotalBytes) : 0;
            if (pct > 100) pct = 100;
            char pctStr[16], doneStr[24], totStr[24], rightStr[64], statusStr[144];
            formatHumanBytes(totalDone, doneStr, sizeof(doneStr));
            formatHumanBytes(jobTotalBytes, totStr, sizeof(totStr));
            snprintf(pctStr, sizeof(pctStr), "%d%%", pct);
            if (speedBPS > 0) {
                snprintf(rightStr, sizeof(rightStr), "%s / %s  (%.2f MB/s)", doneStr, totStr, (double)speedBPS / (1024.0 * 1024.0));
            } else {
                snprintf(rightStr, sizeof(rightStr), "%s / %s", doneStr, totStr);
            }
            snprintf(statusStr, sizeof(statusStr), "HTTP Pull [%d/%d]: %s", fileIdx + 1, filesTotal, relPath);
            uiSetTask(&gUi, "DIRECT HTTP SYNC", titleName, statusStr, UI_TONE_INFO);
            uiSetProgress(&gUi, pct, pctStr, rightStr);
            uiPresent(&gUi);
        }

        if (OSTicksToMilliseconds(now - *lastServerPost) >= 4000) {
            *lastServerPost = now;
            reportSyncPullProgress(sc, jobId, "transferring", fileIdx, filesTotal, relPath, totalDone, jobTotalBytes, speedBPS, "");
        }
    }

    /* Flush any trailing partial bytes so Range resume never loses buffered data */
    if (curBuf != NULL && curUsed > 0) {
        if (useAsync) {
            if (!gSdWriter.writeError) {
                OSMessage wmsg;
                memset(&wmsg, 0, sizeof(wmsg));
                wmsg.message = curBuf;
                wmsg.args[0] = (uint32_t)curUsed;
                OSSendMessage(&gSdWriter.workQ, &wmsg, OS_MESSAGE_FLAGS_BLOCKING);
            }
        } else if (result != -2) {
            if (!writeAllFd(fileFd, curBuf, curUsed)) {
                result = -2;
            }
        }
    }

    if (useAsync) {
        sdWriterStop();
        if (gSdWriter.writeError && result == 1) {
            result = -2;
        }
    }

    close(fileFd);
    close(fd);

    if (result != 1) {
        return result;
    }
    if (stat(destPath, &st) != 0 || (uint64_t)st.st_size != expectedSize) {
        return 0;
    }
    return 1;
}

/* Executes a full Direct HTTP Pull + immediate USB install. Returns titles installed (0 or 1). */
static int runDirectHttpPullJob(
    FSAClientHandle fsa,
    const char *usbPath,
    int usbTarget,
    const ServerConfig *sc,
    const SyncNextResp *pull,
    bool *screenStandby,
    bool *userExited
) {
    char destDir[512];
    snprintf(destDir, sizeof(destDir), "%s/%s", SD_POSIX_INSTALL_DIR, pull->remote_folder);
    mkdirsForDir(destDir);

    /* Check SD free space accounting for already-downloaded bytes on SD */
    uint64_t alreadyOnSD = posixDirSize(destDir);
    uint64_t remainingNeed = pull->total_bytes > alreadyOnSD ? (pull->total_bytes - alreadyOnSD) : 0;
    uint64_t sdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);
    if (sdFree > 0 && remainingNeed + (64ULL * 1024 * 1024) > sdFree) {
        char errBuf[160];
        snprintf(errBuf, sizeof(errBuf), "Not enough SD free space for %s (need %.1f GB, have %.1f GB)",
                 pull->title_name, (double)remainingNeed / (1024.0 * 1024.0 * 1024.0),
                 (double)sdFree / (1024.0 * 1024.0 * 1024.0));
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "%s", errBuf);
        reportSyncPullProgress(sc, pull->job_id, "failed", 0, pull->file_count, "", 0, pull->total_bytes, 0, errBuf);
        uiPresent(&gUi);
        return 0;
    }

    if (!sdWriterAlloc()) {
        reportSyncPullProgress(sc, pull->job_id, "requeue", 0, pull->file_count, "", 0, pull->total_bytes, 0, "Wii U out of memory allocating SD write ring");
        return 0;
    }

    uiSetMode(&gUi, "HTTP PULL", UI_TONE_INFO);
    uiSetTask(&gUi, "DIRECT HTTP SYNC", pull->title_name, "Connecting directly to server (FTP bypassed)...", UI_TONE_INFO);
    uiSetProgress(&gUi, 0, "0%", "Starting...");
    uiSetFooter(&gUi, "[Y] Screen Off  |  [B] Pause & Exit", "Direct HTTP Pull");
    uiAddLog(&gUi, UI_TONE_INFO, "INFO", "Pulling %s (%d files) over Direct HTTP (%dx256KB async)", pull->title_name, pull->file_count, gSdWriter.slotCount);
    uiPresent(&gUi);

    OSTime jobStartTime = OSGetSystemTime();
    OSTime speedAnchorTime = jobStartTime;
    uint64_t speedAnchorBytes = 0;
    uint64_t smoothSpeedBPS = 0;
    OSTime lastUiDraw = 0;
    OSTime lastServerPost = 0;
    uint64_t completedBytes = 0;
    uint64_t transferredThisRun = 0;

    for (int i = 0; i < pull->file_count; i++) {
        const PullFileEntry *fe = &pull->files[i];
        char destFile[512];
        snprintf(destFile, sizeof(destFile), "%s/%s", destDir, fe->rel_path);

        int res = 0;
        for (int attempt = 1; attempt <= 6; attempt++) {
            res = pullSingleFileHTTP(
                sc, pull->job_id, pull->title_name, fe->rel_path, destFile, fe->size,
                i, pull->file_count, completedBytes, pull->total_bytes,
                screenStandby, jobStartTime, &transferredThisRun,
                &speedAnchorTime, &speedAnchorBytes, &smoothSpeedBPS,
                &lastUiDraw, &lastServerPost
            );
            if (res == 1 || res == -1 || res == -2) {
                break;
            }
            uiAddLog(&gUi, UI_TONE_WARN, "WARN", "Wi-Fi blip on %s - resuming (%d/6)...", fe->rel_path, attempt);
            if (!(*screenStandby)) uiPresent(&gUi);
            for (int w = 0; w < 30 && uiProcIsRunning(); w++) {
                uint32_t b = uiPollButtons();
                if (b & VPAD_BUTTON_B) {
                    res = -1;
                    break;
                }
                OSSleepTicks(OSMillisecondsToTicks(100));
            }
            if (res == -1) break;
        }

        if (res == -1) {
            sdWriterFree();
            reportSyncPullProgress(sc, pull->job_id, "requeue", i, pull->file_count, fe->rel_path, completedBytes, pull->total_bytes, 0, "Paused on Wii U - will auto-resume");
            *userExited = true;
            return 0;
        }
        if (res != 1) {
            sdWriterFree();
            char errBuf[160];
            snprintf(errBuf, sizeof(errBuf), "HTTP pull interrupted on %s - re-queued", fe->rel_path);
            uiAddLog(&gUi, UI_TONE_WARN, "WARN", "%s", errBuf);
            reportSyncPullProgress(sc, pull->job_id, res == -2 ? "failed" : "requeue", i, pull->file_count, fe->rel_path, completedBytes, pull->total_bytes, 0, errBuf);
            if (!(*screenStandby)) uiPresent(&gUi);
            return 0;
        }

        completedBytes += fe->size;
        if (!(*screenStandby)) {
            int pct = pull->total_bytes > 0 ? (int)((completedBytes * 100ULL) / pull->total_bytes) : 100;
            char pctStr[16], doneStr[24], totStr[24], rightStr[64];
            formatHumanBytes(completedBytes, doneStr, sizeof(doneStr));
            formatHumanBytes(pull->total_bytes, totStr, sizeof(totStr));
            snprintf(pctStr, sizeof(pctStr), "%d%%", pct);
            if (smoothSpeedBPS > 0) {
                snprintf(rightStr, sizeof(rightStr), "%s / %s  (%.2f MB/s)", doneStr, totStr, (double)smoothSpeedBPS / (1024.0 * 1024.0));
            } else {
                snprintf(rightStr, sizeof(rightStr), "%s / %s", doneStr, totStr);
            }
            uiSetProgress(&gUi, pct, pctStr, rightStr);
            uiPresent(&gUi);
        }
    }

    sdWriterFree();
    refreshStorageCards(fsa, usbPath, -1);
    uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "HTTP Pull complete & verified: %s", pull->title_name);
    reportSyncPullProgress(sc, pull->job_id, "transferred", pull->file_count, pull->file_count, "verified", pull->total_bytes, pull->total_bytes, 0, "");
    if (!(*screenStandby)) uiPresent(&gUi);

    if (!pull->auto_install) {
        return 1;
    }

    /* Immediately install straight to USB HDD with zero wait or wiiload relaunch! */
    memset(&gPullManifest, 0, sizeof(gPullManifest));
    copyBounded(gPullManifest.mode, sizeof(gPullManifest.mode), "install");
    copyBounded(gPullManifest.server_name, sizeof(gPullManifest.server_name), sc->server_name);
    copyBounded(gPullManifest.callback_host, sizeof(gPullManifest.callback_host), sc->host);
    gPullManifest.callback_port = sc->port;
    gPullManifest.delete_sd = pull->delete_sd;
    gPullManifest.job_count = 1;
    gPullManifest.jobs[0].job_id = pull->job_id;
    copyBounded(gPullManifest.jobs[0].folder, sizeof(gPullManifest.jobs[0].folder), pull->remote_folder);
    copyBounded(gPullManifest.jobs[0].name, sizeof(gPullManifest.jobs[0].name), pull->title_name);

    return executeManifest(fsa, usbPath, usbTarget, &gPullManifest, true);
}

/* ==================== Keep-Awake Sync Mode ==================== */

static void renderKeepAwakeScreen(
    uint64_t elapsedSecs,
    int sessionCompleted,
    bool autoExitAfterQueue,
    bool directHttpReady,
    bool httpConnected,
    bool downloadsActive,
    uint64_t quietSecs
) {
    unsigned int hrs = (unsigned int)(elapsedSecs / 3600ULL);
    unsigned int mins = (unsigned int)((elapsedSecs % 3600ULL) / 60ULL);
    unsigned int secs = (unsigned int)(elapsedSecs % 60ULL);

    char stepBuf[48];
    if (sessionCompleted > 0) {
        snprintf(stepBuf, sizeof(stepBuf), "KEEP-AWAKE SYNC  |  %d INSTALLED", sessionCompleted);
    } else {
        snprintf(stepBuf, sizeof(stepBuf), "KEEP-AWAKE SYNC  |  AWAKE %02u:%02u:%02u", hrs, mins, secs);
    }

    char statusBuf[144];
    if (directHttpReady && httpConnected) {
        if (downloadsActive) {
            snprintf(statusBuf, sizeof(statusBuf), "Server downloading from NUS - pulling next as soon as ready...");
        } else if (autoExitAfterQueue && sessionCompleted > 0) {
            int rem = AUTO_EXIT_QUIET_SECS - (int)quietSecs;
            if (rem < 0) rem = 0;
            snprintf(statusBuf, sizeof(statusBuf), "Queue empty - returning to Menu in %dm %02ds", rem / 60, rem % 60);
        } else {
            snprintf(statusBuf, sizeof(statusBuf), "Direct HTTP Pull active (FTP bypassed) - watching queue...");
        }
    } else if (directHttpReady) {
        snprintf(statusBuf, sizeof(statusBuf), "Reconnecting to server over LAN HTTP (Auto Power-Down paused)...");
    } else {
        snprintf(statusBuf, sizeof(statusBuf), "Console awake & FTP active - queue games from Web UI");
    }

    char tipBuf[64];
    snprintf(
        tipBuf, sizeof(tipBuf),
        "[Y] Screen Off  |  [X] Auto-Exit: %s  |  Awake %02u:%02u",
        autoExitAfterQueue ? "ON" : "OFF",
        hrs, mins
    );

    uiSetMode(&gUi, (directHttpReady && httpConnected) ? "HTTP SYNC" : "SYNC AWAKE", UI_TONE_SUCCESS);
    uiSetTask(&gUi, stepBuf, "Keep-Awake Sync Mode", statusBuf, downloadsActive ? UI_TONE_INFO : UI_TONE_SUCCESS);
    uiClearProgress(&gUi);
    copyBounded(gUi.progress_right, sizeof(gUi.progress_right), tipBuf);
    uiSetFooter(&gUi, "[B] Exit to Wii U Menu", "Auto Power-Down: PAUSED");
    uiPresent(&gUi);
}

static void runKeepAwakeSyncLoop(FSAClientHandle fsa, const char *usbPath, int usbTarget) {
    ServerConfig sc;
    bool hasServerCfg = loadServerConfig(&sc);
    if (hasServerCfg && sc.server_name[0]) {
        uiSetHeaderServer(&gUi, sc.server_name);
    }

    writeSyncAwakeMarker(true);
    uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "Auto Power-Down paused (System Settings untouched)");
    if (hasServerCfg) {
        uiAddLog(&gUi, UI_TONE_INFO, "INFO", "Direct HTTP Pull ready (%s:%d - bypasses FTPiiU)", sc.host, sc.port);
    } else {
        uiAddLog(&gUi, UI_TONE_INFO, "INFO", "FTP fallback mode - run 1-Click Install once to enable HTTP Pull");
    }

    char *httpRespBuf = (char *)malloc(HTTP_BUF_SIZE);

    OSTime startTime = OSGetSystemTime();
    OSTime lastHttpPoll = 0;
    OSTime lastManifestCheck = 0;
    OSTime lastStorageCheck = 0;
    OSTime lastDraw = 0;
    OSTime lastActivityTime = startTime;

    uint64_t lastSdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);
    bool httpConnected = false;
    bool downloadsActive = false;
    bool autoExitAfterQueue = true;
    bool screenStandby = false;
    int sessionCompleted = 0;

    renderKeepAwakeScreen(0, 0, autoExitAfterQueue, hasServerCfg, false, false, 0);

    while (uiProcIsRunning()) {
        uint32_t btns = uiPollButtons();
        if (btns != 0) {
            if (screenStandby) {
                uiSetGamePadStandby(false);
                screenStandby = false;
                uiAddLog(&gUi, UI_TONE_INFO, "INFO", "GamePad screen awake");
                renderKeepAwakeScreen(
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                    sessionCompleted, autoExitAfterQueue, hasServerCfg, httpConnected, downloadsActive,
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - lastActivityTime)
                );
                OSSleepTicks(OSMillisecondsToTicks(200));
                continue;
            }
            if (btns & VPAD_BUTTON_B) {
                uiAddLog(&gUi, UI_TONE_INFO, "INFO", "Restoring Auto Power-Down and returning to Menu...");
                uiPresent(&gUi);
                break;
            }
            if (btns & VPAD_BUTTON_Y) {
                screenStandby = true;
                uiAddLog(&gUi, UI_TONE_INFO, "INFO", "GamePad screen standby ON (press any button to wake)");
                renderKeepAwakeScreen(
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                    sessionCompleted, autoExitAfterQueue, hasServerCfg, httpConnected, downloadsActive,
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - lastActivityTime)
                );
                OSSleepTicks(OSMillisecondsToTicks(250));
                uiSetGamePadStandby(true);
                continue;
            }
            if (btns & VPAD_BUTTON_X) {
                autoExitAfterQueue = !autoExitAfterQueue;
                lastActivityTime = OSGetSystemTime();
                uiAddLog(&gUi, UI_TONE_INFO, "INFO", "Auto-exit after queue finishes: %s", autoExitAfterQueue ? "ON" : "OFF");
                renderKeepAwakeScreen(
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                    sessionCompleted, autoExitAfterQueue, hasServerCfg, httpConnected, downloadsActive, 0
                );
            }
        }

        OSTime now = OSGetSystemTime();

        /* 1. Direct HTTP Pull poll every 3s (bypasses ftpiiu_plugin completely!) */
        if (hasServerCfg && httpRespBuf && (lastHttpPoll == 0 || OSTicksToMilliseconds(now - lastHttpPoll) >= 3000)) {
            lastHttpPoll = now;
            if (httpGetText(&sc, "/api/sync/next", httpRespBuf, HTTP_BUF_SIZE)) {
                if (parseSyncNextResponse(httpRespBuf, &sc, &gSyncResp)) {
                    httpConnected = true;
                    if (gSyncResp.server_name[0]) {
                        copyBounded(sc.server_name, sizeof(sc.server_name), gSyncResp.server_name);
                        uiSetHeaderServer(&gUi, sc.server_name);
                    }
                    downloadsActive = gSyncResp.downloads_active;
                    if (downloadsActive) {
                        lastActivityTime = OSGetSystemTime();
                    }

                    if (strcmp(gSyncResp.action, "pull_install") == 0 && gSyncResp.file_count > 0) {
                        bool userExited = false;
                        int done = runDirectHttpPullJob(fsa, usbPath, usbTarget, &sc, &gSyncResp, &screenStandby, &userExited);
                        freeSyncNextResp(&gSyncResp);
                        if (userExited) {
                            break;
                        }
                        if (done > 0) {
                            sessionCompleted += done;
                        }
                        lastActivityTime = OSGetSystemTime();
                        lastHttpPoll = 0; /* Immediately check for next queued game! */
                        refreshStorageCards(fsa, usbPath, -1);
                        if (!screenStandby) {
                            renderKeepAwakeScreen(
                                (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                                sessionCompleted, autoExitAfterQueue, hasServerCfg, true, false, 0
                            );
                        }
                        continue;
                    } else if (strcmp(gSyncResp.action, "scan") == 0 || strcmp(gSyncResp.action, "uninstall") == 0 || strcmp(gSyncResp.action, "install") == 0) {
                        int done = executeManifest(fsa, usbPath, usbTarget, &gSyncResp.manifest, true);
                        bool wasInstall = (strcmp(gSyncResp.action, "install") == 0);
                        freeSyncNextResp(&gSyncResp);
                        if (wasInstall && done > 0) {
                            sessionCompleted += done;
                        }
                        lastActivityTime = OSGetSystemTime();
                        lastHttpPoll = 0;
                        refreshStorageCards(fsa, usbPath, -1);
                        if (!screenStandby) {
                            renderKeepAwakeScreen(
                                (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                                sessionCompleted, autoExitAfterQueue, hasServerCfg, true, false, 0
                            );
                        }
                        continue;
                    }
                    freeSyncNextResp(&gSyncResp);
                }
            } else {
                httpConnected = false;
            }
        }

        /* 2. Fallback: check SD manifest every 3s if Direct HTTP isn't configured or offline */
        if ((!hasServerCfg || !httpConnected) && OSTicksToMilliseconds(now - lastManifestCheck) >= 3000) {
            lastManifestCheck = now;
            if (loadManifest(&gManifest, true)) {
                int done = executeManifest(fsa, usbPath, usbTarget, &gManifest, true);
                if (done > 0) {
                    sessionCompleted += done;
                }
                if (!hasServerCfg && loadServerConfig(&sc)) {
                    hasServerCfg = true;
                }
                lastActivityTime = OSGetSystemTime();
                lastSdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);
                refreshStorageCards(fsa, usbPath, -1);
                if (!screenStandby) {
                    renderKeepAwakeScreen(
                        (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                        sessionCompleted, autoExitAfterQueue, hasServerCfg, httpConnected, downloadsActive, 0
                    );
                }
                continue;
            }
        }

        /* 3. Refresh storage bars every 15s (also keeps USB HDD gently awake) */
        if (OSTicksToMilliseconds(now - lastStorageCheck) >= 15000) {
            lastStorageCheck = now;
            uint64_t curSdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);
            if (curSdFree != lastSdFree) {
                lastActivityTime = now;
                lastSdFree = curSdFree;
            }
            refreshStorageCards(fsa, usbPath, -1);
        }

        uint64_t quietSecs = (uint64_t)OSTicksToSeconds(now - lastActivityTime);
        if (autoExitAfterQueue && sessionCompleted > 0 && !downloadsActive && quietSecs >= AUTO_EXIT_QUIET_SECS) {
            if (screenStandby) {
                uiSetGamePadStandby(false);
                screenStandby = false;
            }
            uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "Queue complete & idle - returning to Menu for normal power saving");
            uiPresent(&gUi);
            OSSleepTicks(OSMillisecondsToTicks(1200));
            break;
        }

        if (!screenStandby && OSTicksToMilliseconds(now - lastDraw) >= 1000) {
            lastDraw = now;
            renderKeepAwakeScreen(
                (uint64_t)OSTicksToSeconds(now - startTime),
                sessionCompleted, autoExitAfterQueue, hasServerCfg, httpConnected, downloadsActive, quietSecs
            );
        }

        OSSleepTicks(OSMillisecondsToTicks(100));
    }

    if (httpRespBuf) {
        free(httpRespBuf);
    }
    if (screenStandby) {
        uiSetGamePadStandby(false);
    }
    writeSyncAwakeMarker(false);
}

static bool isLegacyMiiMakerOrHBL() {
    uint64_t tid = OSGetTitleID();
    return tid == 0x0005000013374842ULL ||
           tid == 0x000500101004A000ULL ||
           tid == 0x000500101004A100ULL ||
           tid == 0x000500101004A200ULL;
}

static void exitToWiiUMenuCleanly() {
    /* Ensure GamePad LCD is awake before handing display back to CafeOS */
    uiSetGamePadStandby(false);

    if (!isLegacyMiiMakerOrHBL() && uiProcIsRunning()) {
        SYSLaunchMenu();
        while (uiProcIsRunning()) {
            OSSleepTicks(OSMillisecondsToTicks(16));
        }
    }
}

static void runSession() {
    if (Mocha_InitLibrary() != MOCHA_RESULT_SUCCESS) {
        uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
        uiSetTask(&gUi, "AROMA REQUIRED", "Mocha initialization failed", "Confirm Aroma CFW & libmocha are active", UI_TONE_ERROR);
        uiClearProgress(&gUi);
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Mocha_InitLibrary failed");
        uiPresent(&gUi);
        uiWaitSecondsOrExit(&gUi, 5, "Menu in");
        exitToWiiUMenuCleanly();
        return;
    }

    FSAInit();
    FSAClientHandle fsa = FSAAddClient(NULL);
    if (fsa < 0) {
        uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
        uiSetTask(&gUi, "STORAGE ERROR", "FSA client initialization failed", "Could not initialize Wii U filesystem client", UI_TONE_ERROR);
        uiClearProgress(&gUi);
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "FSAAddClient failed");
        uiPresent(&gUi);
        uiWaitSecondsOrExit(&gUi, 5, "Menu in");
        exitToWiiUMenuCleanly();
        FSAShutdown();
        Mocha_DeInitLibrary();
        return;
    }

    if (Mocha_UnlockFSClientEx(fsa) != MOCHA_RESULT_SUCCESS) {
        uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
        uiSetTask(&gUi, "PERMISSION ERROR", "Could not unlock FSA client", "Mocha_UnlockFSClientEx failed", UI_TONE_ERROR);
        uiClearProgress(&gUi);
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Mocha_UnlockFSClientEx failed");
        uiPresent(&gUi);
        uiWaitSecondsOrExit(&gUi, 5, "Menu in");
        exitToWiiUMenuCleanly();
        FSADelClient(fsa);
        FSAShutdown();
        Mocha_DeInitLibrary();
        return;
    }

    int usbTarget = 0;
    const char *usbPath = NULL;
    if (fsaDirExists(fsa, USB1_PATH)) {
        usbTarget = 1;
        usbPath = USB1_PATH;
    } else if (fsaDirExists(fsa, USB2_PATH)) {
        usbTarget = 2;
        usbPath = USB2_PATH;
    }
    refreshStorageCards(fsa, usbPath, -1);

    if (loadManifest(&gManifest, false)) {
        /* Launched remotely over wiiload with a queued manifest: execute & return to Menu */
        writeSyncAwakeMarker(false);
        executeManifest(fsa, usbPath, usbTarget, &gManifest, false);
    } else {
        /* Launched manually from Wii U Home Menu: enter Keep-Awake Sync Mode (Direct HTTP Pull) */
        runKeepAwakeSyncLoop(fsa, usbPath, usbTarget);
    }

    /* Transition ProcUI cleanly to Wii U Menu BEFORE tearing down FSA/Mocha (matches AromaUpdater) */
    exitToWiiUMenuCleanly();

    FSADelClient(fsa);
    FSAShutdown();
    Mocha_DeInitLibrary();
}

int main(int argc, char **argv) {
    (void)argc;
    (void)argv;

    WHBProcInit();
    uiInit();
    uiStateReset(&gUi);
    uiPresent(&gUi);

    uint32_t wasAPDEnabled = 0;
    IMIsAPDEnabled(&wasAPDEnabled);
    if (wasAPDEnabled) {
        IMDisableAPD();
    }

    runSession();

    if (wasAPDEnabled) {
        IMEnableAPD();
    }

    uiShutdown();
    WHBProcShutdown();
    return 0;
}
