/*
 * Wii U Auto-Installer & Storage Manager (Aroma)
 *
 * Dual-mode Aroma companion homebrew for wiiu-downloader-web:
 *   1. Remote wiiload launch (manifest present on startup):
 *      Executes mode=install, mode=scan, or mode=uninstall, reports live progress
 *      and USB/SD storage telemetry to the server, and exits cleanly to Wii U Menu.
 *   2. Manual launch from Wii U Menu (no manifest on startup):
 *      Enters Keep-Awake Sync Mode — pauses Auto Power-Down (IMDisableAPD) without
 *      modifying System Settings, keeps Aroma's ftpiiu_plugin running for long FTP
 *      queues, automatically executes manifests as games finish uploading, supports
 *      GamePad screen standby ([Y]), optional auto-exit after queue finishes ([X]),
 *      and instant return to Wii U Menu ([B] / [HOME]).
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
#include <vpad/input.h>
#include <whb/proc.h>

#include "ui.h"

#define SD_POSIX_INSTALL_DIR "fs:/vol/external01/install"
#define MANIFEST_PATH        "fs:/vol/external01/install/.wiiu-autoinstall.cfg"
#define RESULT_PATH          "fs:/vol/external01/install/.wiiu-autoinstall-result.cfg"
#define SYNC_AWAKE_PATH      "fs:/vol/external01/wiiu/apps/.wiiu-sync-awake"
#define MCP_SD_INSTALL_ROOT  "/vol/app_sd/install"
#define SD_FSA_PATH          "/vol/external01"
#define USB1_PATH            "/vol/storage_usb01"
#define USB2_PATH            "/vol/storage_usb02"

#define MAX_JOBS 64
#define MAX_USB_TITLES 2048
#define AUTO_EXIT_QUIET_SECS 300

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

static UiState gUi;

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

    if (requireEndMarker && !sawEnd) {
        return false;
    }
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

    for (int i = 0; i < m->uninstall_count && WHBProcIsRunning(); i++) {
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

    /* mode=install: bind-mount SD to /vol/app_sd only during install so FTPiiU stays conflict-free when idle */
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

            for (int i = 0; i < manifest->job_count && WHBProcIsRunning(); i++) {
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

static void renderKeepAwakeScreen(
    uint64_t elapsedSecs,
    int sessionCompleted,
    bool autoExitAfterQueue,
    bool receivingFTP,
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
    if (receivingFTP) {
        snprintf(statusBuf, sizeof(statusBuf), "Receiving FTP upload on SD... (Auto Power-Down paused)");
    } else if (autoExitAfterQueue && sessionCompleted > 0) {
        int rem = AUTO_EXIT_QUIET_SECS - (int)quietSecs;
        if (rem < 0) rem = 0;
        snprintf(statusBuf, sizeof(statusBuf), "Waiting for next title - auto-return to Menu in %dm %02ds", rem / 60, rem % 60);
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

    uiSetMode(&gUi, "SYNC AWAKE", UI_TONE_SUCCESS);
    uiSetTask(&gUi, stepBuf, "Keep-Awake Sync Mode", statusBuf, receivingFTP ? UI_TONE_INFO : UI_TONE_SUCCESS);
    uiClearProgress(&gUi);
    copyBounded(gUi.progress_right, sizeof(gUi.progress_right), tipBuf);
    uiSetFooter(&gUi, "[B / HOME] Exit to Wii U Menu", "Auto Power-Down: PAUSED");
    uiPresent(&gUi);
}

static void runKeepAwakeSyncLoop(FSAClientHandle fsa, const char *usbPath, int usbTarget) {
    writeSyncAwakeMarker(true);
    uiAddLog(&gUi, UI_TONE_SUCCESS, "OK", "Auto Power-Down paused (System Settings untouched)");
    uiAddLog(&gUi, UI_TONE_INFO, "INFO", "FTPiiU active - press [Y] for GamePad screen standby");

    OSTime startTime = OSGetSystemTime();
    OSTime lastManifestCheck = 0;
    OSTime lastStorageCheck = 0;
    OSTime lastDraw = 0;
    OSTime lastActivityTime = startTime;

    uint64_t lastSdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);
    bool receivingFTP = false;
    bool autoExitAfterQueue = true;
    bool screenStandby = false;
    int sessionCompleted = 0;

    renderKeepAwakeScreen(0, 0, autoExitAfterQueue, false, 0);

    while (WHBProcIsRunning()) {
        uint32_t btns = uiPollButtons();
        if (btns != 0) {
            if (screenStandby) {
                /* First button press wakes the GamePad screen cleanly without triggering exit */
                uiSetGamePadStandby(false);
                screenStandby = false;
                uiAddLog(&gUi, UI_TONE_INFO, "INFO", "GamePad screen awake");
                renderKeepAwakeScreen(
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                    sessionCompleted, autoExitAfterQueue, receivingFTP,
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - lastActivityTime)
                );
                OSSleepTicks(OSMillisecondsToTicks(200));
                continue;
            }
            if (btns & (VPAD_BUTTON_B | VPAD_BUTTON_HOME)) {
                uiAddLog(&gUi, UI_TONE_INFO, "INFO", "Restoring Auto Power-Down and returning to Menu...");
                uiPresent(&gUi);
                break;
            }
            if (btns & VPAD_BUTTON_Y) {
                screenStandby = true;
                uiAddLog(&gUi, UI_TONE_INFO, "INFO", "GamePad screen standby ON (press any button to wake)");
                renderKeepAwakeScreen(
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                    sessionCompleted, autoExitAfterQueue, receivingFTP,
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
                    sessionCompleted, autoExitAfterQueue, receivingFTP, 0
                );
            }
        }

        OSTime now = OSGetSystemTime();

        /* Check every 1.5s for a complete manifest (#END) dropped by wiiu-ftp-worker */
        if (OSTicksToMilliseconds(now - lastManifestCheck) >= 1500) {
            lastManifestCheck = now;
            Manifest m;
            if (loadManifest(&m, true)) {
                int done = executeManifest(fsa, usbPath, usbTarget, &m, true);
                if (done > 0) {
                    sessionCompleted += done;
                }
                lastActivityTime = OSGetSystemTime();
                lastSdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);
                receivingFTP = false;
                refreshStorageCards(fsa, usbPath, -1);
                renderKeepAwakeScreen(
                    (uint64_t)OSTicksToSeconds(OSGetSystemTime() - startTime),
                    sessionCompleted, autoExitAfterQueue, false, 0
                );
                continue;
            }
        }

        /* Refresh USB/SD storage bars every 8s and detect active FTP writes */
        if (OSTicksToMilliseconds(now - lastStorageCheck) >= 8000) {
            lastStorageCheck = now;
            uint64_t curSdFree = getDeviceFreeBytes(fsa, SD_FSA_PATH);
            if (curSdFree != lastSdFree) {
                receivingFTP = true;
                lastActivityTime = now;
                lastSdFree = curSdFree;
            } else if (OSTicksToSeconds(now - lastActivityTime) >= 20) {
                receivingFTP = false;
            }
            refreshStorageCards(fsa, usbPath, -1);
        }

        uint64_t quietSecs = (uint64_t)OSTicksToSeconds(now - lastActivityTime);
        if (autoExitAfterQueue && sessionCompleted > 0 && !receivingFTP && quietSecs >= AUTO_EXIT_QUIET_SECS) {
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
                sessionCompleted, autoExitAfterQueue, receivingFTP, quietSecs
            );
        }

        OSSleepTicks(OSMillisecondsToTicks(100));
    }

    if (screenStandby) {
        uiSetGamePadStandby(false);
    }
    writeSyncAwakeMarker(false);
}

static void runSession() {
    if (Mocha_InitLibrary() != MOCHA_RESULT_SUCCESS) {
        uiSetMode(&gUi, "ERROR", UI_TONE_ERROR);
        uiSetTask(&gUi, "AROMA REQUIRED", "Mocha initialization failed", "Confirm Aroma CFW & libmocha are active", UI_TONE_ERROR);
        uiClearProgress(&gUi);
        uiAddLog(&gUi, UI_TONE_ERROR, "ERR", "Mocha_InitLibrary failed");
        uiPresent(&gUi);
        uiWaitSecondsOrExit(&gUi, 5, "Menu in");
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

    Manifest manifest;
    if (loadManifest(&manifest, false)) {
        /* Launched remotely over wiiload with a queued manifest: execute & return to Menu */
        writeSyncAwakeMarker(false);
        executeManifest(fsa, usbPath, usbTarget, &manifest, false);
    } else {
        /* Launched manually from Wii U Home Menu: enter Keep-Awake Sync Mode */
        runKeepAwakeSyncLoop(fsa, usbPath, usbTarget);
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

    if (!isLegacyMiiMakerOrHBL()) {
        SYSLaunchMenu();
        while (WHBProcIsRunning()) {
            OSSleepTicks(OSMillisecondsToTicks(16));
        }
    }

    uiShutdown();
    WHBProcShutdown();
    return 0;
}
