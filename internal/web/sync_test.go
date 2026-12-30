package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tylermiranda/wiiu-downloader-web/internal/catalog"
	"github.com/tylermiranda/wiiu-downloader-web/internal/downloader"
	"github.com/tylermiranda/wiiu-downloader-web/internal/push"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

func TestDirectHTTPSyncPullLifecycle(t *testing.T) {
	tmp := t.TempDir()
	dlDir := filepath.Join(tmp, "dl")
	st, err := store.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cat, err := catalog.New(filepath.Join(tmp, "cat"))
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	pushSvc, err := push.NewService(st)
	if err != nil {
		t.Fatalf("push.NewService: %v", err)
	}
	mgr := downloader.NewManager(st, cat, dlDir, nil)
	srv := NewServer(st, cat, mgr, pushSvc, tmp, dlDir, RuntimeConfig{
		ServerName:           "Homelab",
		DownloadsDisplayPath: "/downloads/wup",
		Version:              "1.1.0",
	})
	h := srv.Handler()

	// 1. Idle poll returns action=idle, exact Content-Length, and marks SyncPullActive=true.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sync/next", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/sync/next idle status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "action=idle\n") || !strings.Contains(body, "downloads_active=0\n") || !strings.Contains(body, "#END\n") {
		t.Fatalf("unexpected idle sync response:\n%s", body)
	}
	if rec.Header().Get("Content-Length") == "" {
		t.Fatalf("expected explicit Content-Length header on /api/sync/next")
	}
	if !st.IsSyncPullActive(30 * time.Second) {
		t.Fatalf("expected IsSyncPullActive=true immediately after /api/sync/next")
	}

	// 2. Interactive scan_storage request takes priority over idle and resolves immediately.
	if err := st.RequestSDAction("scan-req-1", store.SDActionPayload{
		Action:       "scan_storage",
		TriggerLabel: "Manual storage scan",
		RequestedAt:  time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("RequestSDAction: %v", err)
	}
	recScan := httptest.NewRecorder()
	h.ServeHTTP(recScan, httptest.NewRequest(http.MethodGet, "/api/sync/next", nil))
	if recScan.Code != http.StatusOK || !strings.Contains(recScan.Body.String(), "action=scan\n") {
		t.Fatalf("expected action=scan, got code=%d body=%s", recScan.Code, recScan.Body.String())
	}
	ws, _ := st.GetWorkerState()
	if ws.LastSDAction == nil || !ws.LastSDAction.Success || ws.LastSDAction.RequestID != "scan-req-1" {
		t.Fatalf("expected scan action resolved cleanly, got %+v", ws.LastSDAction)
	}

	// 3. Stage a WUP title locally, enqueue an FTP/sync job, and pull it over HTTP with Range resume!
	gameDir := filepath.Join(dlDir, "wup", "Dr Luigi [0005000010152A00]")
	_ = os.MkdirAll(gameDir, 0o755)
	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	_ = os.WriteFile(filepath.Join(gameDir, "00000000.app"), payload, 0o644)
	_ = os.WriteFile(filepath.Join(gameDir, "title.tmd"), []byte("TMD"), 0o644)

	cfg := store.DefaultSettings()
	cfg.FTPEnabled = true
	cfg.AutoInstallEnabled = true
	_ = st.SaveSettings(cfg)

	job, err := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 10,
		TitleID:       "0005000010152A00",
		TitleName:     "Dr. Luigi",
		LocalPath:     gameDir,
		RemoteFolder:  "Dr Luigi [0005000010152A00]",
		FilesTotal:    2,
		BytesTotal:    int64(len(payload) + 3),
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}

	recPull := httptest.NewRecorder()
	h.ServeHTTP(recPull, httptest.NewRequest(http.MethodGet, "/api/sync/next", nil))
	pullBody := recPull.Body.String()
	if recPull.Code != http.StatusOK || !strings.Contains(pullBody, "action=pull_install\n") || !strings.Contains(pullBody, "file=00000000.app|36\n") {
		t.Fatalf("unexpected pull_install response (code=%d):\n%s", recPull.Code, pullBody)
	}

	// 4. Full file GET + HTTP Range partial resume + path traversal block
	recFile := httptest.NewRecorder()
	h.ServeHTTP(recFile, httptest.NewRequest(http.MethodGet, "/api/sync/jobs/1/file?path=00000000.app", nil))
	if recFile.Code != http.StatusOK || !bytes.Equal(recFile.Body.Bytes(), payload) {
		t.Fatalf("full file GET mismatch: code=%d got=%q", recFile.Code, recFile.Body.String())
	}

	rangeReq := httptest.NewRequest(http.MethodGet, "/api/sync/jobs/1/file?path=00000000.app", nil)
	rangeReq.Header.Set("Range", "bytes=10-")
	recRange := httptest.NewRecorder()
	h.ServeHTTP(recRange, rangeReq)
	if recRange.Code != http.StatusPartialContent || !bytes.Equal(recRange.Body.Bytes(), payload[10:]) {
		t.Fatalf("Range GET mismatch: code=%d got=%q want=%q", recRange.Code, recRange.Body.String(), string(payload[10:]))
	}

	recTrav := httptest.NewRecorder()
	h.ServeHTTP(recTrav, httptest.NewRequest(http.MethodGet, "/api/sync/jobs/1/file?path=../../test.db", nil))
	if recTrav.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal, got %d", recTrav.Code)
	}

	// 5. Progress + completion callback transitions job to transferred & installing
	progBody, _ := json.Marshal(map[string]any{
		"status":       "transferred",
		"files_done":   2,
		"files_total":  2,
		"bytes_done":   len(payload) + 3,
		"bytes_total":  len(payload) + 3,
		"current_file": "title.tmd",
		"speed_bps":    3500000,
	})
	recProg := httptest.NewRecorder()
	h.ServeHTTP(recProg, httptest.NewRequest(http.MethodPost, "/api/sync/jobs/1/progress", bytes.NewReader(progBody)))
	if recProg.Code != http.StatusOK {
		t.Fatalf("POST progress failed: code=%d body=%s", recProg.Code, recProg.Body.String())
	}
	doneJob, _ := st.GetFTPJob(job.ID)
	if doneJob.Status != store.FTPStatusTransferred || doneJob.InstallStatus != store.InstallStatusInstalling {
		t.Fatalf("expected transferred+installing, got status=%s install=%s", doneJob.Status, doneJob.InstallStatus)
	}
}
