/*
 * Wii U Auto-Installer & Storage Manager (Aroma)
 *
 * Launched remotely over wiiload by wiiu-downloader-web's wiiu-ftp-worker.
 * Supports three manifest modes (.wiiu-autoinstall.cfg):
 *   - mode=install   : Installs queued WUP folders strictly to USB storage
 *                      (MCP_INSTALL_TARGET_USB — never internal NAND).
 *   - mode=scan      : Scans USB HDD + SD Card capacity/free space and lists
 *                      all installed USB games/updates/DLC with exact sizes.
 *   - mode=uninstall : Safely uninstalls requested USB-only games/updates/DLC
 *                      via MCP_UninstallTitleAsync (always preserves /usr/save/).
 *
 * Every session finishes by POSTing a live USB/SD storage + USB title inventory
 * snapshot to the server (/api/storage/report) and exiting cleanly to the Wii U Menu.
 */

#include <arpa/inet.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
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
#include <coreinit/thread.h>
#include <coreinit/time.h>
#include <coreinit/title.h>
#include <mocha/mocha.h>
#include <sysapp/launch.h>
#include <whb/log.h>
#include <whb/log_console.h>
#include <whb/proc.h>

#define SD_POSIX_INSTALL_DIR "fs:/vol/external01/install"
#define MANIFEST_PATH        "fs:/vol/external01/install/.wiiu-autoinstall.cfg"
#define RESULT_PATH          "fs:/vol/external01/install/.wiiu-autoinstall-result.cfg"
#define MCP_SD_INSTALL_ROOT  "/vol/app_sd/install"
#define SD_FSA_PATH          "/vol/external01"
#define USB1_PATH            "/vol/storage_usb01"
#define USB2_PATH            "/vol/storage_usb02"

#define MAX_JOBS 64
#define MAX_USB_TITLES 2048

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
    volatile bool processing;
    volatile MCPError err;
} McpCallbackData;

typedef struct {
    char *data;
    size_t len;
    size_t cap;
} StrBuf;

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

static void drawLine(const char *msg) {
    WHBLogPrintf("%s", msg);
    WHBLogConsoleDraw();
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

/* Sends all bytes on a non-blocking TCP socket with bounded select() waits. */
static bool sendAllNonBlocking(int fd, const char *buf, size_t len) {
    size_t sent = 0;
    while (sent < len) {
        fd_set wfds;
        FD_ZERO(&wfds);
        FD_SET(fd, &wfds);
        struct timeval tv;
        tv.tv_sec = 4;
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

/* Best-effort LAN HTTP/1.1 POST back to wiiu-web server. */
static bool postJsonToServer(const Manifest *m, const char *endpointPath, const char *body, size_t bodyLen) {
    if (!m->callback_host[0] || m->callback_port <= 0 || !body) {
        return false;
    }

    int fd = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (fd < 0) {
        return false;
    }

    int flags = fcntl(fd, F_GETFL, 0);
    if (flags >= 0) {
        fcntl(fd, F_SETFL, flags | O_NONBLOCK);
    }

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    addr.sin_port = htons((uint16_t)m->callback_port);
    if (inet_pton(AF_INET, m->callback_host, &addr.sin_addr) != 1) {
        close(fd);
        return false;
    }

    int rc = connect(fd, (struct sockaddr *)&addr, sizeof(addr));
    if (rc != 0 && errno != EINPROGRESS) {
        close(fd);
        return false;
    }

    fd_set wfds;
    FD_ZERO(&wfds);
    FD_SET(fd, &wfds);
    struct timeval tv;
    tv.tv_sec = 3;
    tv.tv_usec = 0;
    if (select(fd + 1, NULL, &wfds, NULL, &tv) <= 0) {
        close(fd);
        return false;
    }
    int soErr = 0;
    socklen_t soLen = sizeof(soErr);
    if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &soErr, &soLen) != 0 || soErr != 0) {
        close(fd);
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
        endpointPath, m->callback_host, m->callback_port, bodyLen
    );
    bool ok = false;
    if (headerLen > 0 && headerLen < (int)sizeof(header)) {
        if (sendAllNonBlocking(fd, header, (size_t)headerLen) &&
            sendAllNonBlocking(fd, body, bodyLen)) {
            ok = true;
            fd_set rfds;
            FD_ZERO(&rfds);
            FD_SET(fd, &rfds);
            struct timeval rtv;
            rtv.tv_sec = 2;
            rtv.tv_usec = 0;
            if (select(fd + 1, &rfds, NULL, NULL, &rtv) > 0) {
                char drain[256];
                recv(fd, drain, sizeof(drain), 0);
            }
        }
    }
    close(fd);
    return ok;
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

static void appendResultFile(int64_t jobId, const char *folder, const char *status, const char *errMsg) {
    FILE *f = fopen(RESULT_PATH, "a");
    if (!f) {
        return;
    }
    fprintf(f, "%lld|%s|%s|%s\n", (long long)jobId, folder, status, errMsg ? errMsg : "");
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

static bool loadManifest(Manifest *m) {
    memset(m, 0, sizeof(*m));
    copyBounded(m->mode, sizeof(m->mode), "install");
    m->delete_sd = true;

    FILE *f = fopen(MANIFEST_PATH, "r");
    if (!f) {
        return false;
    }

    char line[768];
    while (fgets(line, sizeof(line), f)) {
        trimLine(line);
        if (!line[0] || line[0] == '#') continue;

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
            if (!bar1) continue;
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
            if (!bar1) continue;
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
    fclose(f);

    if (strcmp(m->mode, "scan") == 0) {
        return true;
    }
    if (strcmp(m->mode, "uninstall") == 0) {
        return m->uninstall_count > 0;
    }
    return m->job_count > 0;
}

static const char *describeMCPError(uint32_t code) {
    switch (code) {
        case 0xFFFBF3E2: return "Missing title.tmd in install folder (0xFFFBF3E2)";
        case 0xFFFBF43F: return "Corrupt or incomplete WUP files (0xFFFBF43F)";
        case 0xFFFBF440: return "Invalid or unsigned ticket — check Aroma sigpatches (0xFFFBF440)";
        case 0xFFFBF441: return "Invalid title.tik / signature check failed (0xFFFBF441)";
        case 0xFFFBF446: return "Bad title.tik / missing sigpatches (0xFFFBF446)";
        case 0xFFFCFFE9: return "USB storage access failed — check USB drive connection (0xFFFCFFE9)";
        case 0xFFFBFFCB: return "Not enough free space on USB drive (0xFFFBFFCB)";
        case 0xFFFBF27B: return "Install base game to USB first before DLC/update (0xFFFBF27B)";
        default: return NULL;
    }
}

static void sleepSeconds(int secs) {
    for (int i = 0; i < secs * 10 && WHBProcIsRunning(); i++) {
        OSSleepTicks(OSMillisecondsToTicks(100));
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
    drawLine("\nScanning Wii U USB & SD storage...");

    uint64_t usbTotal = getDeviceTotalBytes(fsa, usbPath);
    uint64_t usbFree = getDeviceFreeBytes(fsa, usbPath);
    uint64_t sdTotal = getDeviceTotalBytes(fsa, SD_FSA_PATH);
    uint64_t sdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);

    if (usbTotal > 0) {
        uint64_t usbUsed = (usbTotal > usbFree) ? (usbTotal - usbFree) : 0;
        WHBLogPrintf("  USB HDD: %.2f GB used / %.2f GB total (%.2f GB free)",
                     (double)usbUsed / (1024.0 * 1024.0 * 1024.0),
                     (double)usbTotal / (1024.0 * 1024.0 * 1024.0),
                     (double)usbFree / (1024.0 * 1024.0 * 1024.0));
    } else {
        WHBLogPrintf("  USB HDD: not detected");
    }
    if (sdTotal > 0) {
        uint64_t sdUsed = (sdTotal > sdFree) ? (sdTotal - sdFree) : 0;
        WHBLogPrintf("  SD Card: %.2f GB used / %.2f GB total (%.2f GB free)",
                     (double)sdUsed / (1024.0 * 1024.0 * 1024.0),
                     (double)sdTotal / (1024.0 * 1024.0 * 1024.0),
                     (double)sdFree / (1024.0 * 1024.0 * 1024.0));
    }
    WHBLogConsoleDraw();

    StrBuf sb;
    if (!sbInit(&sb, 16384)) {
        drawLine("  WARNING: Out of memory building storage report");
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
            }
            free(list);
        }
    }

    sbAppendf(&sb, "]}");

    const char *srv = m->server_name[0] ? m->server_name : "server";
    WHBLogPrintf("  Found %u USB titles. Sending report to %s...", (unsigned int)reportedTitles, srv);
    WHBLogConsoleDraw();
    if (postJsonToServer(m, "/api/storage/report", sb.data, sb.len)) {
        WHBLogPrintf("  Storage report synced to %s!", srv);
        WHBLogConsoleDraw();
    } else {
        WHBLogPrintf("  WARNING: Could not reach %s for storage report", srv);
        WHBLogConsoleDraw();
    }
    sbFree(&sb);
}

static void runUninstallBatch(FSAClientHandle fsa, int mcpHandle, const Manifest *m, const char *usbPath) {
    uint32_t liveCount = 0;
    MCPTitleListType *liveList = fetchUsbTitleList(mcpHandle, &liveCount);
    if (!liveList) {
        drawLine("ERROR: Could not read installed USB titles from MCP");
        sleepSeconds(4);
        return;
    }

    int succeeded = 0;
    int failed = 0;
    char lastLabel[160] = "";

    for (int i = 0; i < m->uninstall_count && WHBProcIsRunning(); i++) {
        const UninstallJob *u = &m->uninstalls[i];
        WHBLogPrintf("\n[%d/%d] Uninstalling %s", i + 1, m->uninstall_count, u->name);
        WHBLogConsoleDraw();

        /* Strict USB-only + game/update/DLC/demo allowlist (NEVER NAND, NEVER saves). */
        if (!isAllowedTitleId(u->title_id) || !isUsbTitlePath(u->path)) {
            drawLine("  REFUSED: Title is not an allowlisted USB game/update/DLC.");
            failed++;
            continue;
        }

        /* Cross-verify titleId against live MCP USB list and use authoritative path. */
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
            drawLine("  Skipped: title not found on USB drive (already uninstalled?)");
            failed++;
            continue;
        }

        MCPInstallTitleInfo info __attribute__((__aligned__(0x40)));
        memset(&info, 0, sizeof(info));
        McpCallbackData cbData;
        glueMcpCallback(&info, &cbData);

        MCPError err = MCP_UninstallTitleAsync(mcpHandle, verifiedPath, &info);
        if (err != 0) {
            WHBLogPrintf("  FAILED to start uninstall: 0x%08X", (uint32_t)err);
            WHBLogConsoleDraw();
            failed++;
            continue;
        }

        while (cbData.processing) {
            WHBProcIsRunning();
            OSSleepTicks(OSMillisecondsToTicks(150));
        }

        if (cbData.err != 0) {
            WHBLogPrintf("  FAILED: uninstall error 0x%08X", (uint32_t)cbData.err);
            WHBLogConsoleDraw();
            failed++;
            continue;
        }

        drawLine("  Uninstalled from USB! (Save data preserved)");
        if (!lastLabel[0]) {
            copyBounded(lastLabel, sizeof(lastLabel), u->name);
        }
        succeeded++;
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

    WHBLogPrintf("\nDone! Uninstalled: %d, Failed: %d. Returning to Wii U Menu...", succeeded, failed);
    WHBLogConsoleDraw();
    sleepSeconds(failed > 0 ? 4 : 2);
}

static void runInstallSession() {
    if (Mocha_InitLibrary() != MOCHA_RESULT_SUCCESS) {
        drawLine("ERROR: Mocha_InitLibrary failed (is Aroma running?)");
        sleepSeconds(5);
        return;
    }

    FSAInit();
    FSAClientHandle fsa = FSAAddClient(NULL);
    if (fsa < 0) {
        drawLine("ERROR: FSAAddClient failed");
        sleepSeconds(5);
        FSAShutdown();
        Mocha_DeInitLibrary();
        return;
    }

    bool sdMounted = false;
    if (Mocha_UnlockFSClientEx(fsa) != MOCHA_RESULT_SUCCESS) {
        drawLine("ERROR: Mocha_UnlockFSClientEx failed");
        sleepSeconds(5);
        FSADelClient(fsa);
        FSAShutdown();
        Mocha_DeInitLibrary();
        return;
    }

    if (FSAMount(fsa, SD_FSA_PATH, "/vol/app_sd", FSA_MOUNT_FLAG_BIND_MOUNT, NULL, 0) == FS_ERROR_OK) {
        sdMounted = true;
    } else if (!fsaDirExists(fsa, "/vol/app_sd")) {
        drawLine("ERROR: Failed to bind-mount SD card to /vol/app_sd");
        sleepSeconds(5);
        FSADelClient(fsa);
        FSAShutdown();
        Mocha_DeInitLibrary();
        return;
    }

    Manifest manifest;
    bool fromManifest = loadManifest(&manifest);
    if (!fromManifest) {
        drawLine("No auto-install manifest found.");
        drawLine("Use the Wii U Downloader Web UI to install, uninstall, or scan storage.");
        sleepSeconds(2);
    } else {
        if (manifest.server_name[0]) {
            WHBLogPrintf("Connected server: %s", manifest.server_name);
            WHBLogConsoleDraw();
        }
        /* Detect USB drive (strict USB-only target for install & uninstall). */
        int usbTarget = 0;
        const char *usbPath = NULL;
        if (fsaDirExists(fsa, USB1_PATH)) {
            usbTarget = 1;
            usbPath = USB1_PATH;
        } else if (fsaDirExists(fsa, USB2_PATH)) {
            usbTarget = 2;
            usbPath = USB2_PATH;
        }

        if (strcmp(manifest.mode, "scan") == 0) {
            int mcpHandle = MCP_Open();
            const char *lbl = manifest.trigger_label[0] ? manifest.trigger_label : "Manual storage scan";
            collectAndReportStorage(fsa, mcpHandle, &manifest, usbPath, "scan", lbl);
            if (mcpHandle >= 0) {
                MCP_Close(mcpHandle);
            }
            unlink(MANIFEST_PATH);
            drawLine("\nScan complete! Returning to Wii U Menu...");
            sleepSeconds(1);
        } else if (strcmp(manifest.mode, "uninstall") == 0) {
            if (usbTarget == 0) {
                drawLine("ERROR: No USB drive detected — cannot uninstall USB titles.");
                unlink(MANIFEST_PATH);
                sleepSeconds(4);
            } else {
                int mcpHandle = MCP_Open();
                if (mcpHandle < 0) {
                    drawLine("ERROR: MCP_Open failed");
                    unlink(MANIFEST_PATH);
                    sleepSeconds(4);
                } else {
                    runUninstallBatch(fsa, mcpHandle, &manifest, usbPath);
                    MCP_Close(mcpHandle);
                    unlink(MANIFEST_PATH);
                }
            }
        } else {
            /* mode=install */
            unlink(RESULT_PATH);

            if (usbTarget == 0) {
                const char *noUsbErr = "No USB drive detected — refusing to install to internal NAND";
                drawLine("ERROR: No USB drive detected!");
                drawLine("Refusing to install to internal NAND.");
                for (int i = 0; i < manifest.job_count; i++) {
                    InstallJob *j = &manifest.jobs[i];
                    appendResultFile(j->job_id, j->folder, "failed", noUsbErr);
                    reportToServer(&manifest, j->job_id, j->folder, "failed", 0, 0, 0, noUsbErr);
                }
                unlink(MANIFEST_PATH);
                sleepSeconds(5);
            } else {
                uint64_t usbFree = getDeviceFreeBytes(fsa, usbPath);
                WHBLogPrintf("USB drive ready (%s, %.2f GB free)", usbPath, (double)usbFree / (1024.0 * 1024.0 * 1024.0));
                WHBLogPrintf("Queued titles: %d (delete SD after install: %s)", manifest.job_count, manifest.delete_sd ? "yes" : "no");
                WHBLogConsoleDraw();

                int mcpHandle = MCP_Open();
                if (mcpHandle < 0) {
                    const char *mcpErr = "Failed to open MCP handle";
                    drawLine("ERROR: MCP_Open failed");
                    for (int i = 0; i < manifest.job_count; i++) {
                        InstallJob *j = &manifest.jobs[i];
                        appendResultFile(j->job_id, j->folder, "failed", mcpErr);
                        reportToServer(&manifest, j->job_id, j->folder, "failed", 0, 0, usbFree, mcpErr);
                    }
                    unlink(MANIFEST_PATH);
                    sleepSeconds(5);
                } else {
                    int succeeded = 0;
                    int failed = 0;
                    char firstInstalledName[160] = "";

                    for (int i = 0; i < manifest.job_count && WHBProcIsRunning(); i++) {
                        InstallJob *j = &manifest.jobs[i];
                        char mcpPath[512];
                        char posixPath[512];
                        snprintf(mcpPath, sizeof(mcpPath), "%s/%s", MCP_SD_INSTALL_ROOT, j->folder);
                        snprintf(posixPath, sizeof(posixPath), "%s/%s", SD_POSIX_INSTALL_DIR, j->folder);

                        WHBLogPrintf("\n[%d/%d] %s", i + 1, manifest.job_count, j->name);
                        WHBLogConsoleDraw();

                        uint64_t pkgSize = posixDirSize(posixPath);
                        usbFree = getDeviceFreeBytes(fsa, usbPath);
                        if (pkgSize > 0 && usbFree > 0 && usbFree < pkgSize + (32ULL * 1024 * 1024)) {
                            char errBuf[192];
                            snprintf(errBuf, sizeof(errBuf), "Not enough USB free space (need %.1f MB, have %.1f MB)",
                                     (double)pkgSize / (1024.0 * 1024.0), (double)usbFree / (1024.0 * 1024.0));
                            drawLine(errBuf);
                            appendResultFile(j->job_id, j->folder, "failed", errBuf);
                            reportToServer(&manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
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
                            drawLine(errBuf);
                            appendResultFile(j->job_id, j->folder, "failed", errBuf);
                            reportToServer(&manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                            failed++;
                            continue;
                        }

                        uint32_t tidHigh = ((uint32_t *)&info)[0];
                        if (!isAllowedTitleHigh(tidHigh)) {
                            char errBuf[160];
                            snprintf(errBuf, sizeof(errBuf), "Refusing to auto-install non-game title type 0x%08X", tidHigh);
                            drawLine(errBuf);
                            appendResultFile(j->job_id, j->folder, "failed", errBuf);
                            reportToServer(&manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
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
                            drawLine(errBuf);
                            appendResultFile(j->job_id, j->folder, "failed", errBuf);
                            reportToServer(&manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                            failed++;
                            continue;
                        }

                        McpCallbackData cbData;
                        glueMcpCallback(&info, &cbData);

                        reportToServer(&manifest, j->job_id, j->folder, "installing", 0, pkgSize, usbFree, "");
                        err = MCP_InstallTitleAsync(mcpHandle, mcpPath, &info);
                        if (err != 0) {
                            char errBuf[160];
                            snprintf(errBuf, sizeof(errBuf), "MCP_InstallTitleAsync start failed: 0x%08X", (uint32_t)err);
                            drawLine(errBuf);
                            appendResultFile(j->job_id, j->folder, "failed", errBuf);
                            reportToServer(&manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                            failed++;
                            continue;
                        }

                        MCPInstallProgress prog __attribute__((__aligned__(0x40)));
                        int lastPct = -1;
                        OSTime lastReport = 0;

                        while (cbData.processing) {
                            memset(&prog, 0, sizeof(prog));
                            if (MCP_InstallGetProgress(mcpHandle, &prog) == 0 && prog.inProgress == 1 && prog.sizeTotal > 0) {
                                int pct = (int)((prog.sizeProgress * 100ULL) / prog.sizeTotal);
                                if (pct > 100) pct = 100;
                                if (pct != lastPct && (pct % 5 == 0 || pct == 100)) {
                                    lastPct = pct;
                                    WHBLogPrintf("  Installing to USB: %d%% (%.1f / %.1f MB)",
                                                 pct,
                                                 (double)prog.sizeProgress / (1024.0 * 1024.0),
                                                 (double)prog.sizeTotal / (1024.0 * 1024.0));
                                    WHBLogConsoleDraw();
                                }
                                OSTime now = OSGetSystemTime();
                                if (lastReport == 0 || OSTicksToMilliseconds(now - lastReport) >= 1500) {
                                    lastReport = now;
                                    reportToServer(&manifest, j->job_id, j->folder, "installing", prog.sizeProgress, prog.sizeTotal, usbFree, "");
                                }
                            }
                            WHBProcIsRunning();
                            OSSleepTicks(OSMillisecondsToTicks(200));
                        }

                        if (cbData.err != 0) {
                            char errBuf[220];
                            const char *desc = describeMCPError((uint32_t)cbData.err);
                            if (desc) {
                                copyBounded(errBuf, sizeof(errBuf), desc);
                            } else {
                                snprintf(errBuf, sizeof(errBuf), "Install error 0x%08X", (uint32_t)cbData.err);
                            }
                            WHBLogPrintf("  FAILED: %s", errBuf);
                            WHBLogConsoleDraw();
                            appendResultFile(j->job_id, j->folder, "failed", errBuf);
                            usbFree = getDeviceFreeBytes(fsa, usbPath);
                            reportToServer(&manifest, j->job_id, j->folder, "failed", 0, pkgSize, usbFree, errBuf);
                            failed++;
                            continue;
                        }

                        drawLine("  Installed to USB successfully!");
                        if (manifest.delete_sd) {
                            drawLine("  Cleaning up SD staging folder...");
                            removeDirRecursive(posixPath);
                        }
                        usbFree = getDeviceFreeBytes(fsa, usbPath);
                        appendResultFile(j->job_id, j->folder, "installed", "");
                        reportToServer(&manifest, j->job_id, j->folder, "installed", pkgSize, pkgSize, usbFree, "");
                        if (!firstInstalledName[0]) {
                            copyBounded(firstInstalledName, sizeof(firstInstalledName), j->name);
                        }
                        succeeded++;
                    }

                    /* Always push updated USB/SD storage snapshot + USB inventory to server! */
                    char summary[160];
                    if (succeeded == 1 && firstInstalledName[0]) {
                        snprintf(summary, sizeof(summary), "Installed %s", firstInstalledName);
                    } else if (succeeded > 1) {
                        snprintf(summary, sizeof(summary), "Installed %d titles", succeeded);
                    } else {
                        copyBounded(summary, sizeof(summary), "Post-install storage check");
                    }
                    collectAndReportStorage(fsa, mcpHandle, &manifest, usbPath, "install", summary);

                    MCP_Close(mcpHandle);
                    unlink(MANIFEST_PATH);

                    WHBLogPrintf("\nDone! Installed: %d, Failed: %d. Returning to Wii U Menu...", succeeded, failed);
                    WHBLogConsoleDraw();
                    sleepSeconds(failed > 0 ? 5 : 2);
                }
            }
        }
    }

    if (sdMounted) {
        FSAUnmount(fsa, "/vol/app_sd", FSA_UNMOUNT_FLAG_BIND_MOUNT);
    }
    FSADelClient(fsa);
    FSAShutdown();
    Mocha_DeInitLibrary();
}

static bool isLegacyMiiMakerOrHBL() {
    uint64_t tid = OSGetTitleID();
    return tid == 0x0005000013374842ULL ||
           tid == 0x000500101004A000ULL ||
           tid == 0x000500101004A100ULL ||
           tid == 0x000500101004A200ULL;
}

int main(int argc, char **argv) {
    (void)argc;
    (void)argv;

    WHBProcInit();
    WHBLogConsoleSetColor(0x161B26FF);
    WHBLogConsoleInit();

    drawLine("============================================");
    drawLine("     Wii U Auto-Installer & Storage Mgr");
    drawLine("============================================");

    uint32_t wasAPDEnabled = 0;
    IMIsAPDEnabled(&wasAPDEnabled);
    if (wasAPDEnabled) {
        IMDisableAPD();
    }

    runInstallSession();

    if (wasAPDEnabled) {
        IMEnableAPD();
    }

    if (!isLegacyMiiMakerOrHBL()) {
        SYSLaunchMenu();
        while (WHBProcIsRunning()) {
            OSSleepTicks(OSMillisecondsToTicks(16));
        }
    }

    WHBLogConsoleFree();
    WHBProcShutdown();
    return 0;
}
