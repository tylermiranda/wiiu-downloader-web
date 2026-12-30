#pragma once

#include <stdbool.h>
#include <stdint.h>

typedef enum {
    UI_TONE_IDLE = 0,
    UI_TONE_INFO,
    UI_TONE_SUCCESS,
    UI_TONE_WARN,
    UI_TONE_ERROR
} UiTone;

#define UI_MAX_LOGS 4

typedef struct {
    UiTone tone;
    char tag[8];
    char text[112];
} UiLogEntry;

typedef struct {
    char server_name[64];
    char mode_badge[24];
    UiTone mode_tone;

    char step_label[48];
    char title[128];
    char status[144];
    UiTone status_tone;

    bool show_progress;
    bool indeterminate;
    int progress_pct;
    uint32_t anim_frame;
    char progress_left[32];
    char progress_right[64];

    uint64_t usb_total_bytes;
    uint64_t usb_free_bytes;
    uint64_t sd_total_bytes;
    uint64_t sd_free_bytes;
    int usb_title_count;

    int log_count;
    UiLogEntry logs[UI_MAX_LOGS];

    char footer_left[80];
    char footer_right[48];
    bool cancel_requested;
} UiState;

typedef void (*UiPutPixelFn)(void *ctx, int x, int y, uint32_t rgbx);
typedef void (*UiClearFn)(void *ctx, uint32_t rgbx);

/* Core state helpers */
void uiStateReset(UiState *st);
void uiSetMode(UiState *st, const char *badge, UiTone tone);
void uiSetHeaderServer(UiState *st, const char *serverName);
void uiSetTask(UiState *st, const char *stepLabel, const char *title, const char *status, UiTone statusTone);
void uiSetProgress(UiState *st, int pct, const char *leftText, const char *rightText);
void uiSetIndeterminate(UiState *st, const char *rightText);
void uiClearProgress(UiState *st);
void uiSetStorage(UiState *st, uint64_t usbTotal, uint64_t usbFree, uint64_t sdTotal, uint64_t sdFree, int usbTitleCount);
void uiAddLog(UiState *st, UiTone tone, const char *tag, const char *fmt, ...);
void uiSetFooter(UiState *st, const char *leftText, const char *rightText);

/* Platform-independent pixel renderer (used on Wii U OSScreen & host preview tests) */
void uiRenderCanvas(const UiState *st, int width, int height, UiClearFn clearFn, UiPutPixelFn putPx, void *ctx);

#ifdef __WIIU__
/* Wii U OSScreen + MEM1 + ProcUI lifecycle & VPAD input */
bool uiInit(void);
void uiShutdown(void);
bool uiProcIsRunning(void);
void uiPresent(const UiState *st);
uint32_t uiPollButtons(void);
bool uiPollButtonPressed(uint32_t buttonMask);
bool uiPollExitRequested(void);
bool uiPollCancelRequested(UiState *st);
void uiSetGamePadStandby(bool standby);
void uiWaitSecondsOrExit(UiState *st, int seconds, const char *exitPrefix);
#endif
