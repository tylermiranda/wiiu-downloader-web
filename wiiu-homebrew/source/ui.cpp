#include "ui.h"

#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#ifdef __WIIU__
#include <coreinit/cache.h>
#include <coreinit/memfrmheap.h>
#include <coreinit/memheap.h>
#include <coreinit/screen.h>
#include <coreinit/thread.h>
#include <coreinit/time.h>
#include <proc_ui/procui.h>
#include <vpad/input.h>
#include <whb/proc.h>
#endif

/* Dark-slate + Wii U cyan-blue palette (RGBX8: 0xRRGGBB00) */
static const uint32_t COL_BG          = 0x0B111B00u;
static const uint32_t COL_HEADER      = 0x111A2700u;
static const uint32_t COL_CARD        = 0x141F2E00u;
static const uint32_t COL_INSET       = 0x0D141F00u;
static const uint32_t COL_BORDER      = 0x24344A00u;
static const uint32_t COL_TRACK       = 0x090F1800u;

static const uint32_t COL_ACCENT      = 0x009AC700u;
static const uint32_t COL_ACCENT_HI   = 0x38BDF800u;
static const uint32_t COL_ACCENT_BG   = 0x0C2C3E00u;

static const uint32_t COL_SUCCESS     = 0x22C55E00u;
static const uint32_t COL_SUCCESS_BG  = 0x0F2D1D00u;

static const uint32_t COL_WARN        = 0xF59E0B00u;
static const uint32_t COL_WARN_BG     = 0x2F220B00u;

static const uint32_t COL_ERROR       = 0xEF444400u;
static const uint32_t COL_ERROR_BG    = 0x33141800u;

static const uint32_t COL_IDLE        = 0x94A3B800u;
static const uint32_t COL_IDLE_BG     = 0x1E293B00u;

static const uint32_t COL_TEXT        = 0xF1F5F900u;
static const uint32_t COL_TEXT_MUTED  = 0x94A3B800u;
static const uint32_t COL_TEXT_DIM    = 0x64748B00u;

/*
 * Crisp 5x7 bitmap font (ASCII 32..126).
 * Each entry has 7 rows; bits 4..0 represent left..right pixels (MSB = x=0).
 */
static const uint8_t FONT5X7[95][7] = {
    {0x00,0x00,0x00,0x00,0x00,0x00,0x00}, /* ' ' 32 */
    {0x04,0x04,0x04,0x04,0x04,0x00,0x04}, /* '!' 33 */
    {0x0A,0x0A,0x0A,0x00,0x00,0x00,0x00}, /* '"' 34 */
    {0x0A,0x0A,0x1F,0x0A,0x1F,0x0A,0x0A}, /* '#' 35 */
    {0x04,0x0F,0x14,0x0E,0x05,0x1E,0x04}, /* '$' 36 */
    {0x18,0x19,0x02,0x04,0x08,0x13,0x03}, /* '%' 37 */
    {0x0C,0x12,0x14,0x08,0x15,0x12,0x0D}, /* '&' 38 */
    {0x06,0x04,0x08,0x00,0x00,0x00,0x00}, /* '\'' 39 */
    {0x02,0x04,0x08,0x08,0x08,0x04,0x02}, /* '(' 40 */
    {0x08,0x04,0x02,0x02,0x02,0x04,0x08}, /* ')' 41 */
    {0x00,0x04,0x15,0x0E,0x15,0x04,0x00}, /* '*' 42 */
    {0x00,0x04,0x04,0x1F,0x04,0x04,0x00}, /* '+' 43 */
    {0x00,0x00,0x00,0x00,0x06,0x04,0x08}, /* ',' 44 */
    {0x00,0x00,0x00,0x1F,0x00,0x00,0x00}, /* '-' 45 */
    {0x00,0x00,0x00,0x00,0x00,0x06,0x06}, /* '.' 46 */
    {0x00,0x01,0x02,0x04,0x08,0x10,0x00}, /* '/' 47 */
    {0x0E,0x11,0x13,0x15,0x19,0x11,0x0E}, /* '0' 48 */
    {0x04,0x0C,0x04,0x04,0x04,0x04,0x0E}, /* '1' 49 */
    {0x0E,0x11,0x01,0x02,0x04,0x08,0x1F}, /* '2' 50 */
    {0x1F,0x02,0x04,0x02,0x01,0x11,0x0E}, /* '3' 51 */
    {0x02,0x06,0x0A,0x12,0x1F,0x02,0x02}, /* '4' 52 */
    {0x1F,0x10,0x1E,0x01,0x01,0x11,0x0E}, /* '5' 53 */
    {0x06,0x08,0x10,0x1E,0x11,0x11,0x0E}, /* '6' 54 */
    {0x1F,0x01,0x02,0x04,0x08,0x08,0x08}, /* '7' 55 */
    {0x0E,0x11,0x11,0x0E,0x11,0x11,0x0E}, /* '8' 56 */
    {0x0E,0x11,0x11,0x0F,0x01,0x02,0x0C}, /* '9' 57 */
    {0x00,0x06,0x06,0x00,0x06,0x06,0x00}, /* ':' 58 */
    {0x00,0x06,0x06,0x00,0x06,0x04,0x08}, /* ';' 59 */
    {0x02,0x04,0x08,0x10,0x08,0x04,0x02}, /* '<' 60 */
    {0x00,0x00,0x1F,0x00,0x1F,0x00,0x00}, /* '=' 61 */
    {0x08,0x04,0x02,0x01,0x02,0x04,0x08}, /* '>' 62 */
    {0x0E,0x11,0x01,0x02,0x04,0x00,0x04}, /* '?' 63 */
    {0x0E,0x11,0x01,0x0D,0x15,0x15,0x0E}, /* '@' 64 */
    {0x0E,0x11,0x11,0x11,0x1F,0x11,0x11}, /* 'A' 65 */
    {0x1E,0x11,0x11,0x1E,0x11,0x11,0x1E}, /* 'B' 66 */
    {0x0E,0x11,0x10,0x10,0x10,0x11,0x0E}, /* 'C' 67 */
    {0x1C,0x12,0x11,0x11,0x11,0x12,0x1C}, /* 'D' 68 */
    {0x1F,0x10,0x10,0x1E,0x10,0x10,0x1F}, /* 'E' 69 */
    {0x1F,0x10,0x10,0x1E,0x10,0x10,0x10}, /* 'F' 70 */
    {0x0E,0x11,0x10,0x17,0x11,0x11,0x0F}, /* 'G' 71 */
    {0x11,0x11,0x11,0x1F,0x11,0x11,0x11}, /* 'H' 72 */
    {0x0E,0x04,0x04,0x04,0x04,0x04,0x0E}, /* 'I' 73 */
    {0x07,0x02,0x02,0x02,0x02,0x12,0x0C}, /* 'J' 74 */
    {0x11,0x12,0x14,0x18,0x14,0x12,0x11}, /* 'K' 75 */
    {0x10,0x10,0x10,0x10,0x10,0x10,0x1F}, /* 'L' 76 */
    {0x11,0x1B,0x15,0x15,0x11,0x11,0x11}, /* 'M' 77 */
    {0x11,0x11,0x19,0x15,0x13,0x11,0x11}, /* 'N' 78 */
    {0x0E,0x11,0x11,0x11,0x11,0x11,0x0E}, /* 'O' 79 */
    {0x1E,0x11,0x11,0x1E,0x10,0x10,0x10}, /* 'P' 80 */
    {0x0E,0x11,0x11,0x11,0x15,0x12,0x0D}, /* 'Q' 81 */
    {0x1E,0x11,0x11,0x1E,0x14,0x12,0x11}, /* 'R' 82 */
    {0x0F,0x10,0x10,0x0E,0x01,0x01,0x1E}, /* 'S' 83 */
    {0x1F,0x04,0x04,0x04,0x04,0x04,0x04}, /* 'T' 84 */
    {0x11,0x11,0x11,0x11,0x11,0x11,0x0E}, /* 'U' 85 */
    {0x11,0x11,0x11,0x11,0x11,0x0A,0x04}, /* 'V' 86 */
    {0x11,0x11,0x11,0x15,0x15,0x15,0x0A}, /* 'W' 87 */
    {0x11,0x11,0x0A,0x04,0x0A,0x11,0x11}, /* 'X' 88 */
    {0x11,0x11,0x11,0x0A,0x04,0x04,0x04}, /* 'Y' 89 */
    {0x1F,0x01,0x02,0x04,0x08,0x10,0x1F}, /* 'Z' 90 */
    {0x0E,0x08,0x08,0x08,0x08,0x08,0x0E}, /* '[' 91 */
    {0x00,0x10,0x08,0x04,0x02,0x01,0x00}, /* '\\' 92 */
    {0x0E,0x02,0x02,0x02,0x02,0x02,0x0E}, /* ']' 93 */
    {0x04,0x0A,0x11,0x00,0x00,0x00,0x00}, /* '^' 94 */
    {0x00,0x00,0x00,0x00,0x00,0x00,0x1F}, /* '_' 95 */
    {0x08,0x04,0x02,0x00,0x00,0x00,0x00}, /* '`' 96 */
    {0x00,0x00,0x0E,0x01,0x0F,0x11,0x0F}, /* 'a' 97 */
    {0x10,0x10,0x16,0x19,0x11,0x11,0x1E}, /* 'b' 98 */
    {0x00,0x00,0x0E,0x10,0x10,0x11,0x0E}, /* 'c' 99 */
    {0x01,0x01,0x0D,0x13,0x11,0x11,0x0F}, /* 'd' 100 */
    {0x00,0x00,0x0E,0x11,0x1F,0x10,0x0E}, /* 'e' 101 */
    {0x06,0x09,0x08,0x1C,0x08,0x08,0x08}, /* 'f' 102 */
    {0x00,0x00,0x0F,0x11,0x0F,0x01,0x0E}, /* 'g' 103 */
    {0x10,0x10,0x16,0x19,0x11,0x11,0x11}, /* 'h' 104 */
    {0x04,0x00,0x0C,0x04,0x04,0x04,0x0E}, /* 'i' 105 */
    {0x02,0x00,0x06,0x02,0x02,0x12,0x0C}, /* 'j' 106 */
    {0x10,0x10,0x12,0x14,0x18,0x14,0x12}, /* 'k' 107 */
    {0x0C,0x04,0x04,0x04,0x04,0x04,0x0E}, /* 'l' 108 */
    {0x00,0x00,0x1A,0x15,0x15,0x11,0x11}, /* 'm' 109 */
    {0x00,0x00,0x16,0x19,0x11,0x11,0x11}, /* 'n' 110 */
    {0x00,0x00,0x0E,0x11,0x11,0x11,0x0E}, /* 'o' 111 */
    {0x00,0x00,0x1E,0x11,0x1E,0x10,0x10}, /* 'p' 112 */
    {0x00,0x00,0x0D,0x13,0x0F,0x01,0x01}, /* 'q' 113 */
    {0x00,0x00,0x16,0x19,0x10,0x10,0x10}, /* 'r' 114 */
    {0x00,0x00,0x0E,0x10,0x0E,0x01,0x1E}, /* 's' 115 */
    {0x08,0x08,0x1C,0x08,0x08,0x09,0x06}, /* 't' 116 */
    {0x00,0x00,0x11,0x11,0x11,0x13,0x0D}, /* 'u' 117 */
    {0x00,0x00,0x11,0x11,0x11,0x0A,0x04}, /* 'v' 118 */
    {0x00,0x00,0x11,0x11,0x15,0x15,0x0A}, /* 'w' 119 */
    {0x00,0x00,0x11,0x0A,0x04,0x0A,0x11}, /* 'x' 120 */
    {0x00,0x00,0x11,0x11,0x0F,0x01,0x0E}, /* 'y' 121 */
    {0x00,0x00,0x1F,0x02,0x04,0x08,0x1F}, /* 'z' 122 */
    {0x02,0x04,0x04,0x08,0x04,0x04,0x02}, /* '{' 123 */
    {0x04,0x04,0x04,0x04,0x04,0x04,0x04}, /* '|' 124 */
    {0x08,0x04,0x04,0x02,0x04,0x04,0x08}, /* '}' 125 */
    {0x00,0x08,0x15,0x02,0x00,0x00,0x00}, /* '~' 126 */
};

static void copyStr(char *dst, size_t dstSize, const char *src) {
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

static void toneColors(UiTone tone, uint32_t *fg, uint32_t *bg) {
    switch (tone) {
        case UI_TONE_INFO:
            *fg = COL_ACCENT_HI;
            *bg = COL_ACCENT_BG;
            break;
        case UI_TONE_SUCCESS:
            *fg = COL_SUCCESS;
            *bg = COL_SUCCESS_BG;
            break;
        case UI_TONE_WARN:
            *fg = COL_WARN;
            *bg = COL_WARN_BG;
            break;
        case UI_TONE_ERROR:
            *fg = COL_ERROR;
            *bg = COL_ERROR_BG;
            break;
        default:
            *fg = COL_IDLE;
            *bg = COL_IDLE_BG;
            break;
    }
}

void uiStateReset(UiState *st) {
    memset(st, 0, sizeof(*st));
    copyStr(st->server_name, sizeof(st->server_name), "Server");
    copyStr(st->mode_badge, sizeof(st->mode_badge), "STARTING");
    st->mode_tone = UI_TONE_INFO;
    copyStr(st->step_label, sizeof(st->step_label), "INITIALIZING");
    copyStr(st->title, sizeof(st->title), "Wii U Auto-Installer");
    copyStr(st->status, sizeof(st->status), "Connecting to Aroma & storage devices...");
    st->status_tone = UI_TONE_INFO;
    copyStr(st->footer_left, sizeof(st->footer_left), "Please wait...");
    copyStr(st->footer_right, sizeof(st->footer_right), "USB-Only Guard: ON");
}

void uiSetMode(UiState *st, const char *badge, UiTone tone) {
    copyStr(st->mode_badge, sizeof(st->mode_badge), badge);
    st->mode_tone = tone;
}

void uiSetHeaderServer(UiState *st, const char *serverName) {
    if (serverName && serverName[0]) {
        copyStr(st->server_name, sizeof(st->server_name), serverName);
    }
}

void uiSetTask(UiState *st, const char *stepLabel, const char *title, const char *status, UiTone statusTone) {
    if (stepLabel) copyStr(st->step_label, sizeof(st->step_label), stepLabel);
    if (title) copyStr(st->title, sizeof(st->title), title);
    if (status) copyStr(st->status, sizeof(st->status), status);
    st->status_tone = statusTone;
}

void uiSetProgress(UiState *st, int pct, const char *leftText, const char *rightText) {
    if (pct < 0) pct = 0;
    if (pct > 100) pct = 100;
    st->show_progress = true;
    st->indeterminate = false;
    st->progress_pct = pct;
    copyStr(st->progress_left, sizeof(st->progress_left), leftText ? leftText : "");
    copyStr(st->progress_right, sizeof(st->progress_right), rightText ? rightText : "");
}

void uiSetIndeterminate(UiState *st, const char *rightText) {
    st->show_progress = true;
    st->indeterminate = true;
    st->anim_frame++;
    copyStr(st->progress_left, sizeof(st->progress_left), "Working...");
    copyStr(st->progress_right, sizeof(st->progress_right), rightText ? rightText : "");
}

void uiClearProgress(UiState *st) {
    st->show_progress = false;
    st->indeterminate = false;
    st->progress_pct = 0;
    st->progress_left[0] = '\0';
    st->progress_right[0] = '\0';
}

void uiSetStorage(UiState *st, uint64_t usbTotal, uint64_t usbFree, uint64_t sdTotal, uint64_t sdFree, int usbTitleCount) {
    if (usbTotal > 0) {
        st->usb_total_bytes = usbTotal;
        st->usb_free_bytes = usbFree;
    }
    if (sdTotal > 0) {
        st->sd_total_bytes = sdTotal;
        st->sd_free_bytes = sdFree;
    }
    if (usbTitleCount >= 0) {
        st->usb_title_count = usbTitleCount;
    }
}

void uiAddLog(UiState *st, UiTone tone, const char *tag, const char *fmt, ...) {
    char buf[112];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(buf, sizeof(buf), fmt, ap);
    va_end(ap);

    if (st->log_count < UI_MAX_LOGS) {
        UiLogEntry *e = &st->logs[st->log_count++];
        e->tone = tone;
        copyStr(e->tag, sizeof(e->tag), tag ? tag : "INFO");
        copyStr(e->text, sizeof(e->text), buf);
    } else {
        for (int i = 1; i < UI_MAX_LOGS; i++) {
            st->logs[i - 1] = st->logs[i];
        }
        UiLogEntry *e = &st->logs[UI_MAX_LOGS - 1];
        e->tone = tone;
        copyStr(e->tag, sizeof(e->tag), tag ? tag : "INFO");
        copyStr(e->text, sizeof(e->text), buf);
    }
}

void uiSetFooter(UiState *st, const char *leftText, const char *rightText) {
    if (leftText) copyStr(st->footer_left, sizeof(st->footer_left), leftText);
    if (rightText) copyStr(st->footer_right, sizeof(st->footer_right), rightText);
}

/* ==================== Software Drawing Primitives ==================== */

typedef struct {
    int W;
    int H;
    UiPutPixelFn putPx;
    void *ctx;
} Canvas;

static inline void px(const Canvas *c, int x, int y, uint32_t col) {
    if (x >= 0 && y >= 0 && x < c->W && y < c->H) {
        c->putPx(c->ctx, x, y, col);
    }
}

static void fillRect(const Canvas *c, int x, int y, int w, int h, uint32_t col) {
    if (w <= 0 || h <= 0) return;
    int x0 = x < 0 ? 0 : x;
    int y0 = y < 0 ? 0 : y;
    int x1 = x + w > c->W ? c->W : x + w;
    int y1 = y + h > c->H ? c->H : y + h;
    for (int yy = y0; yy < y1; yy++) {
        for (int xx = x0; xx < x1; xx++) {
            c->putPx(c->ctx, xx, yy, col);
        }
    }
}

/* Rounded rectangle with crisp 4px cut/bevel corners and optional 1px border */
static void fillRoundedRect(const Canvas *c, int x, int y, int w, int h, int r, uint32_t fill, uint32_t border) {
    if (w <= 0 || h <= 0) return;
    if (r < 0) r = 0;
    if (r > w / 2) r = w / 2;
    if (r > h / 2) r = h / 2;

    for (int dy = 0; dy < h; dy++) {
        int inset = 0;
        if (r >= 4) {
            if (dy == 0 || dy == h - 1) inset = 3;
            else if (dy == 1 || dy == h - 2) inset = 1;
            else if (dy == 2 || dy == h - 3) inset = 1;
        } else if (r >= 2) {
            if (dy == 0 || dy == h - 1) inset = 1;
        }
        int rx0 = x + inset;
        int rx1 = x + w - inset;
        int yy = y + dy;
        if (yy < 0 || yy >= c->H) continue;

        bool isTopOrBot = (dy == 0 || dy == h - 1);
        for (int xx = rx0; xx < rx1; xx++) {
            if (xx < 0 || xx >= c->W) continue;
            bool isEdge = isTopOrBot || xx == rx0 || xx == rx1 - 1;
            if (r >= 4 && (dy == 1 || dy == h - 2) && (xx <= rx0 + 1 || xx >= rx1 - 2)) {
                isEdge = true;
            }
            c->putPx(c->ctx, xx, yy, (border && isEdge) ? border : fill);
        }
    }
}

/* Advances through UTF-8 strings cleanly, mapping common punctuation to ASCII. */
static char nextAsciiChar(const char **p) {
    unsigned char c = (unsigned char)**p;
    if (c == 0) return 0;
    (*p)++;
    if (c < 0x80) {
        return (char)c;
    }
    /* UTF-8 3-byte sequences (e.g. em-dash E2 80 94, en-dash E2 80 93, bullet E2 80 A2, TM E2 84 A2) */
    if ((c & 0xF0) == 0xE0) {
        unsigned char b1 = (unsigned char)(*p)[0];
        unsigned char b2 = b1 ? (unsigned char)(*p)[1] : 0;
        if (b1) (*p)++;
        if (b2) (*p)++;
        if (c == 0xE2 && b1 == 0x80 && (b2 == 0x93 || b2 == 0x94)) return '-';
        if (c == 0xE2 && b1 == 0x80 && (b2 == 0x98 || b2 == 0x99)) return '\'';
        if (c == 0xE2 && b1 == 0x80 && (b2 == 0x9C || b2 == 0x9D)) return '"';
        if (c == 0xE2 && b1 == 0x80 && b2 == 0xA2) return '*';
        if (c == 0xE2 && b1 == 0x84 && b2 == 0xA2) return ' ';
        return ' ';
    }
    /* UTF-8 2-byte or 4-byte sequences */
    if ((c & 0xE0) == 0xC0) {
        if (**p) (*p)++;
        return ' ';
    }
    if ((c & 0xF8) == 0xF0) {
        for (int k = 0; k < 3 && **p; k++) (*p)++;
        return ' ';
    }
    return ' ';
}

static int measureText(const char *s, int scale) {
    if (!s || !s[0] || scale <= 0) return 0;
    int count = 0;
    const char *p = s;
    while (*p) {
        (void)nextAsciiChar(&p);
        count++;
    }
    return count > 0 ? (count * 6 * scale - scale) : 0;
}

static void drawChar(const Canvas *c, int x, int y, int scale, uint32_t col, char ch) {
    unsigned char uc = (unsigned char)ch;
    if (uc < 32 || uc > 126) uc = ' ';
    const uint8_t *rows = FONT5X7[uc - 32];
    for (int r = 0; r < 7; r++) {
        uint8_t bits = rows[r];
        if (!bits) continue;
        for (int colBit = 0; colBit < 5; colBit++) {
            if (bits & (1u << (4 - colBit))) {
                int bx = x + colBit * scale;
                int by = y + r * scale;
                for (int sy = 0; sy < scale; sy++) {
                    for (int sx = 0; sx < scale; sx++) {
                        px(c, bx + sx, by + sy, col);
                    }
                }
            }
        }
    }
}

static void drawText(const Canvas *c, int x, int y, int scale, uint32_t col, const char *s) {
    if (!s) return;
    int cx = x;
    int step = 6 * scale;
    const char *p = s;
    while (*p) {
        char ch = nextAsciiChar(&p);
        drawChar(c, cx, y, scale, col, ch);
        cx += step;
    }
}

static void drawTextTrunc(const Canvas *c, int x, int y, int maxW, int scale, uint32_t col, const char *s) {
    if (!s || maxW <= 0) return;
    int step = 6 * scale;
    int maxChars = (maxW + scale) / step;
    if (maxChars <= 0) return;

    char clean[160];
    int len = 0;
    const char *p = s;
    while (*p && len < (int)sizeof(clean) - 1) {
        clean[len++] = nextAsciiChar(&p);
    }
    clean[len] = '\0';

    if (len <= maxChars) {
        drawText(c, x, y, scale, col, clean);
        return;
    }

    int keep = maxChars > 3 ? maxChars - 3 : maxChars;
    if (keep >= (int)sizeof(clean) - 4) keep = (int)sizeof(clean) - 4;
    if (maxChars > 3) {
        clean[keep] = '.';
        clean[keep + 1] = '.';
        clean[keep + 2] = '.';
        clean[keep + 3] = '\0';
    } else {
        clean[keep] = '\0';
    }
    drawText(c, x, y, scale, col, clean);
}

static void drawPill(const Canvas *c, int rightX, int y, int h, int scale, const char *label, UiTone tone) {
    uint32_t fg = 0, bg = 0;
    toneColors(tone, &fg, &bg);
    int padX = 12;
    int tw = measureText(label, scale);
    int pw = tw + padX * 2;
    int px0 = rightX - pw;
    fillRoundedRect(c, px0, y, pw, h, 4, bg, fg);
    int ty = y + (h - 7 * scale) / 2;
    drawText(c, px0 + padX, ty, scale, fg, label);
}

/* Draws a sleek minimalist Wii U GamePad mark inside a rounded accent badge */
static void drawAppIcon(const Canvas *c, int x, int y, int size) {
    fillRoundedRect(c, x, y, size, size, 4, COL_ACCENT_BG, COL_ACCENT);
    /* Outer gamepad silhouette */
    int gw = (size * 68) / 100;
    int gh = (size * 44) / 100;
    int gx = x + (size - gw) / 2;
    int gy = y + (size - gh) / 2;
    fillRoundedRect(c, gx, gy, gw, gh, 2, COL_ACCENT, COL_ACCENT_HI);
    /* Inner screen */
    int sw = (gw * 52) / 100;
    int sh = (gh * 62) / 100;
    int sx = gx + (gw - sw) / 2;
    int sy = gy + (gh - sh) / 2;
    fillRect(c, sx, sy, sw, sh, COL_BG);
    /* Small download arrow accent inside inner screen */
    int mid = sx + sw / 2;
    fillRect(c, mid - 1, sy + 2, 2, sh - 5, COL_ACCENT_HI);
    fillRect(c, mid - 3, sy + sh - 5, 6, 2, COL_ACCENT_HI);
}

static void formatGB(uint64_t bytes, char *out, size_t outSize) {
    double gb = (double)bytes / (1024.0 * 1024.0 * 1024.0);
    if (gb >= 100.0) {
        snprintf(out, outSize, "%.0f GB", gb);
    } else {
        snprintf(out, outSize, "%.1f GB", gb);
    }
}

static void drawStorageCard(
    const Canvas *c,
    int x, int y, int w, int h,
    int scale,
    const char *label,
    uint64_t totalBytes,
    uint64_t freeBytes,
    uint32_t barColor,
    const char *extraBadge
) {
    fillRoundedRect(c, x, y, w, h, 4, COL_CARD, COL_BORDER);
    int pad = (h >= 84) ? 16 : 12;
    int topY = y + pad - 2;
    drawText(c, x + pad, topY, scale, COL_TEXT_MUTED, label);

    char statBuf[64];
    int pct = 0;
    if (totalBytes > 0) {
        uint64_t used = totalBytes > freeBytes ? (totalBytes - freeBytes) : 0;
        pct = (int)((used * 100ULL) / totalBytes);
        if (pct > 100) pct = 100;
        char freeStr[24], totStr[24];
        formatGB(freeBytes, freeStr, sizeof(freeStr));
        formatGB(totalBytes, totStr, sizeof(totStr));
        if (extraBadge && extraBadge[0]) {
            snprintf(statBuf, sizeof(statBuf), "%s free / %s (%s)", freeStr, totStr, extraBadge);
        } else {
            snprintf(statBuf, sizeof(statBuf), "%s free / %s", freeStr, totStr);
        }
    } else {
        copyStr(statBuf, sizeof(statBuf), "Not detected");
    }

    int statW = measureText(statBuf, scale);
    int labelW = measureText(label, scale);
    int availW = w - pad * 2 - labelW - 12;
    if (statW <= availW) {
        drawText(c, x + w - pad - statW, topY, scale, totalBytes > 0 ? COL_TEXT : COL_TEXT_DIM, statBuf);
    } else {
        drawTextTrunc(c, x + pad + labelW + 12, topY, availW, scale, totalBytes > 0 ? COL_TEXT : COL_TEXT_DIM, statBuf);
    }

    int barH = (h >= 84) ? 12 : 10;
    int barY = y + h - pad - barH;
    int barW = w - pad * 2;
    fillRoundedRect(c, x + pad, barY, barW, barH, 2, COL_TRACK, COL_BORDER);
    if (totalBytes > 0 && pct > 0) {
        int fw = ((barW - 2) * pct) / 100;
        if (fw < 4) fw = 4;
        uint32_t col = (pct >= 90) ? COL_WARN : barColor;
        fillRect(c, x + pad + 1, barY + 1, fw, barH - 2, col);
    }
}

void uiRenderCanvas(const UiState *st, int W, int H, UiClearFn clearFn, UiPutPixelFn putPx, void *ctx) {
    if (!st || !clearFn || !putPx || W <= 0 || H <= 0) return;

    clearFn(ctx, COL_BG);
    Canvas c = {W, H, putPx, ctx};

    /* Responsive layout metrics: TV (1280x720) vs GamePad (854x480) */
    const bool isTV = (W >= 1200 && H >= 700);
    const int marginX    = isTV ? 56 : 24;
    const int contentW   = W - marginX * 2;
    const int headerH    = isTV ? 88 : 62;
    const int footerH    = isTV ? 52 : 36;
    const int bodyScale  = isTV ? 2 : 2;
    const int smallScale = isTV ? 2 : 1;
    const int titleScale = isTV ? 4 : 3;

    /* ==================== 1. HEADER BAR ==================== */
    fillRect(&c, 0, 0, W, headerH, COL_HEADER);
    fillRect(&c, 0, headerH - 2, W, 2, COL_ACCENT);

    int iconSize = isTV ? 48 : 38;
    int iconY = (headerH - 2 - iconSize) / 2;
    drawAppIcon(&c, marginX, iconY, iconSize);

    int textX = marginX + iconSize + (isTV ? 18 : 14);
    int headTitleScale = isTV ? 3 : 2;
    int headSubScale   = isTV ? 2 : 1;
    int headTitleY = isTV ? 16 : 12;
    int headSubY   = headTitleY + 7 * headTitleScale + (isTV ? 10 : 8);

    drawText(&c, textX, headTitleY, headTitleScale, COL_TEXT, "Wii U Auto-Installer");
    char subBuf[96];
    snprintf(subBuf, sizeof(subBuf), "Connected to %s  |  USB-Only Mode", st->server_name[0] ? st->server_name : "Server");
    drawTextTrunc(&c, textX, headSubY, contentW - iconSize - 240, headSubScale, COL_TEXT_MUTED, subBuf);

    int pillH = isTV ? 38 : 30;
    int pillY = (headerH - 2 - pillH) / 2;
    drawPill(&c, W - marginX, pillY, pillH, isTV ? 2 : 2, st->mode_badge, st->mode_tone);

    /* ==================== 2. MAIN HERO CARD ==================== */
    int gap = isTV ? 22 : 12;
    int heroY = headerH + (isTV ? 24 : 14);
    int heroH = isTV ? 268 : 184;
    fillRoundedRect(&c, marginX, heroY, contentW, heroH, 4, COL_CARD, COL_BORDER);

    int cardPadX = isTV ? 28 : 20;
    int cardInnerW = contentW - cardPadX * 2;
    int curY = heroY + (isTV ? 22 : 14);

    /* Step label */
    drawTextTrunc(&c, marginX + cardPadX, curY, cardInnerW, isTV ? 2 : 2, COL_ACCENT_HI, st->step_label);
    curY += 7 * 2 + (isTV ? 14 : 10);

    /* Main Title (auto-fits scale cleanly if long) */
    int tScale = titleScale;
    if (measureText(st->title, tScale) > cardInnerW && tScale > 2) {
        tScale--;
    }
    drawTextTrunc(&c, marginX + cardPadX, curY, cardInnerW, tScale, COL_TEXT, st->title);
    curY += 7 * tScale + (isTV ? 16 : 12);

    /* Status line with colored indicator dot */
    uint32_t stFg = COL_TEXT_MUTED, stBg = COL_IDLE_BG;
    toneColors(st->status_tone, &stFg, &stBg);
    int dotSz = isTV ? 10 : 8;
    fillRect(&c, marginX + cardPadX, curY + (7 * bodyScale - dotSz) / 2, dotSz, dotSz, stFg);
    drawTextTrunc(&c, marginX + cardPadX + dotSz + 10, curY, cardInnerW - dotSz - 10, bodyScale, stFg, st->status);
    curY += 7 * bodyScale + (isTV ? 24 : 16);

    /* Progress Bar (or clean calm divider when idle) */
    int barH = isTV ? 34 : 26;
    if (st->show_progress) {
        int barX = marginX + cardPadX;
        fillRoundedRect(&c, barX, curY, cardInnerW, barH, 4, COL_TRACK, COL_BORDER);
        if (st->indeterminate) {
            int segW = cardInnerW / 4;
            int travel = cardInnerW - segW - 4;
            int pos = travel > 0 ? (int)((st->anim_frame * 24u) % (uint32_t)(travel * 2)) : 0;
            if (pos > travel) pos = travel * 2 - pos;
            fillRect(&c, barX + 2 + pos, curY + 2, segW, barH - 4, COL_ACCENT);
            fillRect(&c, barX + 2 + pos, curY + 2, segW, 4, COL_ACCENT_HI);
        } else if (st->progress_pct > 0) {
            int fillW = ((cardInnerW - 4) * st->progress_pct) / 100;
            if (fillW < 6) fillW = 6;
            uint32_t fillCol = (st->mode_tone == UI_TONE_SUCCESS) ? COL_SUCCESS : COL_ACCENT;
            uint32_t hiCol   = (st->mode_tone == UI_TONE_SUCCESS) ? 0x4ADE8000u : COL_ACCENT_HI;
            fillRect(&c, barX + 2, curY + 2, fillW, barH - 4, fillCol);
            fillRect(&c, barX + 2, curY + 2, fillW, 4, hiCol);
        }

        int statY = curY + barH + (isTV ? 14 : 10);
        drawText(&c, barX, statY, bodyScale, COL_TEXT, st->progress_left);
        int rw = measureText(st->progress_right, bodyScale);
        if (rw > 0) {
            int rx = barX + cardInnerW - rw;
            int minRx = barX + measureText(st->progress_left, bodyScale) + 16;
            if (rx < minRx) rx = minRx;
            drawTextTrunc(&c, rx, statY, barX + cardInnerW - rx, bodyScale, COL_TEXT_MUTED, st->progress_right);
        }
    } else {
        /* Subtle calm guidance pill when no progress bar is shown */
        int tipH = isTV ? 44 : 34;
        fillRoundedRect(&c, marginX + cardPadX, curY, cardInnerW, tipH, 4, COL_INSET, COL_BORDER);
        const char *tipTxt = st->progress_right[0]
            ? st->progress_right
            : "Queue games, scans, or uninstalls from Wii U Downloader Web.";
        drawTextTrunc(
            &c,
            marginX + cardPadX + 14,
            curY + (tipH - 7 * bodyScale) / 2,
            cardInnerW - 28,
            bodyScale,
            COL_TEXT_MUTED,
            tipTxt
        );
    }

    /* ==================== 3. STORAGE CAPACITY ROW ==================== */
    int storY = heroY + heroH + gap;
    int storH = isTV ? 92 : 62;
    int storGap = isTV ? 20 : 14;
    int storW = (contentW - storGap) / 2;

    char usbExtra[24] = "";
    if (st->usb_title_count > 0) {
        snprintf(usbExtra, sizeof(usbExtra), "%d titles", st->usb_title_count);
    }
    drawStorageCard(
        &c, marginX, storY, storW, storH,
        2,
        isTV ? "USB HDD" : "USB",
        st->usb_total_bytes, st->usb_free_bytes,
        COL_ACCENT, isTV ? usbExtra : ""
    );
    drawStorageCard(
        &c, marginX + storW + storGap, storY, contentW - storW - storGap, storH,
        2,
        isTV ? "SD CARD" : "SD",
        st->sd_total_bytes, st->sd_free_bytes,
        COL_SUCCESS, ""
    );

    /* ==================== 4. ACTIVITY LOG PANEL ==================== */
    int logY = storY + storH + gap;
    int footerY = H - footerH;
    int logH = footerY - logY - (isTV ? 16 : 10);
    if (logH >= 48) {
        fillRoundedRect(&c, marginX, logY, contentW, logH, 4, COL_INSET, COL_BORDER);
        int lScale = isTV ? 2 : 2;
        int rowH = isTV ? 28 : 22;
        int padTop = (isTV ? 14 : 10);
        int maxRows = (logH - padTop * 2 + 4) / rowH;
        if (maxRows > UI_MAX_LOGS) maxRows = UI_MAX_LOGS;
        if (maxRows < 1) maxRows = 1;

        int startIdx = st->log_count > maxRows ? st->log_count - maxRows : 0;
        int drawY = logY + padTop;
        for (int i = startIdx; i < st->log_count; i++) {
            const UiLogEntry *e = &st->logs[i];
            uint32_t fg = COL_TEXT_MUTED, bg = COL_IDLE_BG;
            toneColors(e->tone, &fg, &bg);

            char tagBuf[16];
            snprintf(tagBuf, sizeof(tagBuf), "[%s]", e->tag);
            int tagX = marginX + 16;
            drawText(&c, tagX, drawY, lScale, fg, tagBuf);
            int msgX = tagX + measureText("[WARN]", lScale) + 12;
            drawTextTrunc(&c, msgX, drawY, (marginX + contentW - 16) - msgX, lScale, COL_TEXT_MUTED, e->text);
            drawY += rowH;
        }
    }

    /* ==================== 5. BOTTOM FOOTER BAR ==================== */
    fillRect(&c, 0, footerY, W, footerH, COL_HEADER);
    fillRect(&c, 0, footerY, W, 1, COL_BORDER);

    int fScale = isTV ? 2 : (smallScale == 1 ? 2 : 2);
    int fTextY = footerY + (footerH - 7 * fScale) / 2;
    uint32_t leftCol = st->cancel_requested ? COL_WARN : COL_TEXT;
    const char *leftTxt = st->cancel_requested ? "Stopping after current title finishes..." : st->footer_left;
    drawTextTrunc(&c, marginX, fTextY, (contentW * 65) / 100, fScale, leftCol, leftTxt);

    int rw = measureText(st->footer_right, fScale);
    if (rw > 0) {
        int rx = W - marginX - rw;
        int dotR = isTV ? 8 : 6;
        fillRect(&c, rx - dotR - 8, footerY + (footerH - dotR) / 2, dotR, dotR, COL_SUCCESS);
        drawText(&c, rx, fTextY, fScale, COL_TEXT_MUTED, st->footer_right);
    }
}

/* ==================== Wii U OSScreen + ProcUI + VPAD ==================== */
#ifdef __WIIU__

static const uint32_t UI_MEM1_TAG = 0x57495549u; /* 'WIUI' */
static void *sTvBuf = nullptr;
static void *sDrcBuf = nullptr;
static uint32_t sTvSize = 0;
static uint32_t sDrcSize = 0;
static bool sAcquired = false;
static bool sInited = false;
static bool sProcRunning = true;
static uint32_t sPrevButtons = 0;
static OSTime sStartTime = 0;

bool uiProcIsRunning(void) {
    if (!sProcRunning) {
        return false;
    }
    if (!WHBProcIsRunning()) {
        sProcRunning = false;
        return false;
    }
    return true;
}

static uint32_t uiProcAcquire(void *context) {
    (void)context;
    if (sAcquired) {
        return 0;
    }
    MEMHeapHandle mem1 = MEMGetBaseHeapHandle(MEM_BASE_HEAP_MEM1);
    MEMRecordStateForFrmHeap(mem1, UI_MEM1_TAG);

    sTvSize = OSScreenGetBufferSizeEx(SCREEN_TV);
    sDrcSize = OSScreenGetBufferSizeEx(SCREEN_DRC);

    sTvBuf = MEMAllocFromFrmHeapEx(mem1, sTvSize, 0x100);
    sDrcBuf = MEMAllocFromFrmHeapEx(mem1, sDrcSize, 0x100);

    if (sTvBuf && sDrcBuf) {
        OSScreenSetBufferEx(SCREEN_TV, sTvBuf);
        OSScreenSetBufferEx(SCREEN_DRC, sDrcBuf);
        sAcquired = true;
    }
    return 0;
}

static uint32_t uiProcRelease(void *context) {
    (void)context;
    if (sAcquired) {
        /* Never call OSScreenEnableEx(..., FALSE) here: CafeOS/Wii U Menu takes over display scanout */
        MEMHeapHandle mem1 = MEMGetBaseHeapHandle(MEM_BASE_HEAP_MEM1);
        MEMFreeByStateToFrmHeap(mem1, UI_MEM1_TAG);
        sTvBuf = nullptr;
        sDrcBuf = nullptr;
        sAcquired = false;
    }
    return 0;
}

static void osScreenClearCb(void *ctx, uint32_t rgbx) {
    OSScreenID scr = *(OSScreenID *)ctx;
    OSScreenClearBufferEx(scr, rgbx);
}

static void osScreenPutPxCb(void *ctx, int x, int y, uint32_t rgbx) {
    OSScreenID scr = *(OSScreenID *)ctx;
    OSScreenPutPixelEx(scr, (uint32_t)x, (uint32_t)y, rgbx);
}

bool uiInit(void) {
    if (sInited) return true;
    sProcRunning = true;
    OSScreenInit();
    uiProcAcquire(nullptr);
    if (sAcquired) {
        OSScreenEnableEx(SCREEN_TV, TRUE);
        OSScreenEnableEx(SCREEN_DRC, TRUE);
        /* Clear both front and back buffers so no stale frame ever flashes */
        for (int i = 0; i < 2; i++) {
            OSScreenClearBufferEx(SCREEN_TV, COL_BG);
            OSScreenClearBufferEx(SCREEN_DRC, COL_BG);
            DCFlushRange(sTvBuf, sTvSize);
            DCFlushRange(sDrcBuf, sDrcSize);
            OSScreenFlipBuffersEx(SCREEN_TV);
            OSScreenFlipBuffersEx(SCREEN_DRC);
        }
    }
    ProcUIRegisterCallback(PROCUI_CALLBACK_ACQUIRE, uiProcAcquire, nullptr, 100);
    ProcUIRegisterCallback(PROCUI_CALLBACK_RELEASE, uiProcRelease, nullptr, 100);
    sStartTime = OSGetSystemTime();
    sPrevButtons = 0;
    sInited = true;
    return sAcquired;
}

void uiShutdown(void) {
    if (!sInited) return;
    /* Match WUT WHBLogConsoleFree & AromaUpdater DrawUtils::DeInit:
     * NEVER call OSScreenShutdown() after ProcUI already released foreground (!sAcquired),
     * or CafeOS hangs on a black screen with GamePad display off during Wii U Menu handoff. */
    if (sAcquired) {
        OSScreenShutdown();
        uiProcRelease(nullptr);
    }
    sInited = false;
}

void uiPresent(const UiState *st) {
    if (!sInited || !sAcquired || !sTvBuf || !sDrcBuf || !st) return;

    OSScreenID tv = SCREEN_TV;
    OSScreenID drc = SCREEN_DRC;

    uiRenderCanvas(st, 1280, 720, osScreenClearCb, osScreenPutPxCb, &tv);
    uiRenderCanvas(st, 854, 480, osScreenClearCb, osScreenPutPxCb, &drc);

    DCFlushRange(sTvBuf, sTvSize);
    DCFlushRange(sDrcBuf, sDrcSize);

    OSScreenFlipBuffersEx(SCREEN_TV);
    OSScreenFlipBuffersEx(SCREEN_DRC);
}

uint32_t uiPollButtons(void) {
    /* Brief 350ms launch debounce so holding A on Wii U Menu doesn't trigger instant exit */
    if (OSTicksToMilliseconds(OSGetSystemTime() - sStartTime) < 350) {
        return 0;
    }
    VPADStatus vpad;
    VPADReadError err = VPAD_READ_SUCCESS;
    if (VPADRead(VPAD_CHAN_0, &vpad, 1, &err) <= 0 || err != VPAD_READ_SUCCESS) {
        return 0;
    }
    uint32_t trig = vpad.trigger | (vpad.hold & ~sPrevButtons);
    sPrevButtons = vpad.hold;
    return trig;
}

bool uiPollButtonPressed(uint32_t buttonMask) {
    return (uiPollButtons() & buttonMask) != 0;
}

static bool sStandbyActive = false;

void uiSetGamePadStandby(bool standby) {
    if (standby == sStandbyActive) {
        return;
    }
    sStandbyActive = standby;
    VPADSetLcdMode(VPAD_CHAN_0, standby ? VPAD_LCD_STANDBY : VPAD_LCD_ON);
}

bool uiPollExitRequested(void) {
    if (!uiProcIsRunning()) {
        return true;
    }
    return uiPollButtonPressed(VPAD_BUTTON_B | VPAD_BUTTON_A);
}

bool uiPollCancelRequested(UiState *st) {
    if (!uiProcIsRunning()) {
        if (st) st->cancel_requested = true;
        return true;
    }
    if (uiPollButtonPressed(VPAD_BUTTON_B)) {
        if (st && !st->cancel_requested) {
            st->cancel_requested = true;
            uiAddLog(st, UI_TONE_WARN, "WARN", "Cancel requested: stopping after current operation");
            uiPresent(st);
        }
        return true;
    }
    return st ? st->cancel_requested : false;
}

void uiWaitSecondsOrExit(UiState *st, int seconds, const char *exitPrefix) {
    if (seconds <= 0) return;
    int totalTicks = seconds * 10;
    int lastSec = -1;
    for (int i = 0; i < totalTicks; i++) {
        if (uiPollExitRequested()) {
            return;
        }
        int rem = (totalTicks - i + 9) / 10;
        if (rem != lastSec && st) {
            lastSec = rem;
            char rightBuf[48];
            snprintf(rightBuf, sizeof(rightBuf), "%s %ds", exitPrefix ? exitPrefix : "Menu in", rem);
            uiSetFooter(st, "[B / A] Return to Wii U Menu", rightBuf);
            uiPresent(st);
        }
        OSSleepTicks(OSMillisecondsToTicks(100));
    }
}

#endif /* __WIIU__ */
