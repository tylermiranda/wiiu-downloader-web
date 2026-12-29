package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/tylermiranda/wiiu-downloader-web/internal/catalog"
	"github.com/tylermiranda/wiiu-downloader-web/internal/downloader"
	"github.com/tylermiranda/wiiu-downloader-web/internal/push"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

func TestWebAPIEndpoints(t *testing.T) {
	tmp := t.TempDir()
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
	mgr := downloader.NewManager(st, cat, filepath.Join(tmp, "dl"), nil)
	srv := NewServer(st, cat, mgr, pushSvc, tmp, filepath.Join(tmp, "dl"), RuntimeConfig{
		ServerName:           "Homelab",
		DownloadsDisplayPath: "/downloads/wup",
		Version:              "1.0.0",
	})
	h := srv.Handler()

	// 1. Health & runtime config endpoints
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/health status = %d", rec.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if health["status"] != "ok" || health["catalog_count"].(float64) < 2000 || health["server_name"] != "Homelab" {
		t.Fatalf("unexpected health payload: %+v", health)
	}

	recCfg := httptest.NewRecorder()
	h.ServeHTTP(recCfg, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if recCfg.Code != http.StatusOK || !bytes.Contains(recCfg.Body.Bytes(), []byte(`"server_name":"Homelab"`)) {
		t.Fatalf("GET /api/config failed: status=%d body=%s", recCfg.Code, recCfg.Body.String())
	}

	// 2. Search titles
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/titles?q=Zelda&region=usa&category=game", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/titles status = %d", rec.Code)
	}
	var searchRes catalog.SearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &searchRes); err != nil {
		t.Fatalf("unmarshal search: %v", err)
	}
	if searchRes.Total == 0 {
		t.Fatalf("expected Zelda USA game results")
	}

	// 3. Settings PUT & GET
	body := []byte(`{"default_region":"usa","ftp_enabled":true,"ftp_auto_queue":true,"ftp_host":"192.0.2.77","ftp_port":21,"ftp_user":"anonymous","ftp_remote_dir":"/fs/vol/external01/install","ftp_poll_interval_sec":20,"ftp_delete_after_transfer":false}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	var cfg store.Settings
	_ = json.Unmarshal(rec.Body.Bytes(), &cfg)
	if cfg.FTPHost != "192.0.2.77" || cfg.FTPPollIntervalSec != 20 {
		t.Fatalf("unexpected settings after PUT: %+v", cfg)
	}

	// 4. Enqueue download
	enqBody := []byte(`{"items":[{"title_id":"000500001010EC00"}]}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/queue", bytes.NewReader(enqBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/queue status = %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Embedded index.html & mobile anti-zoom rules served at / and /styles.css
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("Wii U Downloader")) || !bytes.Contains(rec.Body.Bytes(), []byte("maximum-scale=1, user-scalable=no, viewport-fit=cover")) {
		t.Fatalf("GET / failed or missing locked mobile viewport: status=%d", rec.Code)
	}
	recCSS := httptest.NewRecorder()
	h.ServeHTTP(recCSS, httptest.NewRequest(http.MethodGet, "/styles.css", nil))
	if recCSS.Code != http.StatusOK || !bytes.Contains(recCSS.Body.Bytes(), []byte("font-size: 16px;")) || !bytes.Contains(recCSS.Body.Bytes(), []byte("touch-action: manipulation;")) {
		t.Fatalf("GET /styles.css missing mobile anti-zoom rules: status=%d", recCSS.Code)
	}

	// 6. Sorted + multiplayer query on /api/titles
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/titles?region=usa&category=game&multiplayer=4p&sort=rating&dir=desc&page=1&limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/titles multiplayer/rating status = %d", rec.Code)
	}
	var mpRes catalog.SearchResult
	_ = json.Unmarshal(rec.Body.Bytes(), &mpRes)
	if len(mpRes.Items) == 0 || mpRes.Items[0].Rating == 0 || mpRes.Items[0].LocalPlayers < 4 {
		t.Fatalf("unexpected multiplayer rating sorted result: %+v", mpRes.Items)
	}

	// 7. VAPID public key + push subscribe/unsubscribe
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/push/vapid-key", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("public_key")) {
		t.Fatalf("GET /api/push/vapid-key failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	subBody := []byte(`{"endpoint":"https://push.test/1","keys":{"p256dh":"abc","auth":"def"}}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/push/subscribe", bytes.NewReader(subBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/push/subscribe failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 8. Install report saves usb_free_bytes and enqueues notification
	repBody := []byte(`{"ftp_job_id":0,"remote_folder":"Mario Kart 8","status":"installed","bytes_done":1000,"bytes_total":1000,"usb_free_bytes":1234567890}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/install/report", bytes.NewReader(repBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/install/report failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	ws, _ := st.GetWorkerState()
	if ws.USBFreeBytes != 1234567890 {
		t.Fatalf("expected usb_free_bytes=1234567890, got %d", ws.USBFreeBytes)
	}

	// 9. Storage report -> GET /api/storage enriched with Catalog name + history snapshot
	storRep := []byte(`{
		"trigger": "scan",
		"trigger_label": "Manual scan",
		"usb_total_bytes": 500000000000,
		"usb_free_bytes": 320000000000,
		"sd_total_bytes": 128000000000,
		"sd_free_bytes": 90000000000,
		"titles": [
			{"title_id": "000500001010EC00", "path": "/vol/storage_usb01/usr/title/00050000/1010ec00", "size_bytes": 4900000000}
		]
	}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/storage/report", bytes.NewReader(storRep)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/storage/report failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/storage?days=30", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("MARIO KART 8")) {
		t.Fatalf("GET /api/storage expected catalog-enriched Mario Kart 8, status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 10. Uninstall endpoint refuses NAND / system titles
	badUninst := []byte(`{"titles":[{"title_id":"000500001010EC00","path":"/vol/storage_mlc01/usr/title/00050000/1010ec00","name":"NAND"}]}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/storage/uninstall", bytes.NewReader(badUninst)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 refusing NAND uninstall, got %d body=%s", rec.Code, rec.Body.String())
	}
}
