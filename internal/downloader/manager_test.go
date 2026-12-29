package downloader

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	wiiudownloader "github.com/Xpl0itU/WiiUDownloader"
	"github.com/tylermiranda/wiiu-downloader-web/internal/catalog"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

func TestManagerDownloadsAndAutoQueuesFTP(t *testing.T) {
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

	dlDir := filepath.Join(tmp, "downloads")
	mgr := NewManager(st, cat, dlDir, nil)

	// Fake NUS downloader writing realistic WUP Installer files.
	mgr.downloadFn = func(titleID, outputDir string, version int, doDecrypt bool, reporter wiiudownloader.ProgressReporter, deleteEncrypted bool, client *http.Client, decryptOutputDir string) error {
		if err := os.MkdirAll(outputDir, 0o755); err != nil {
			return err
		}
		reporter.ResetTotals()
		reporter.SetDownloadSize(3072)
		reporter.SetStartTime(time.Now())

		files := map[string][]byte{
			"title.tmd":    make([]byte, 512),
			"title.tik":    make([]byte, 512),
			"title.cert":   make([]byte, 1024),
			"00000000.app": make([]byte, 1024),
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(outputDir, name), content, 0o644); err != nil {
				return err
			}
			reporter.UpdateDownloadProgress(int64(len(content)), name)
			reporter.MarkFileAsDone(name)
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	job, err := st.EnqueueDownload(store.EnqueueDownloadInput{
		TitleID:    "000500001010EC00",
		TitleIDNum: 0x000500001010EC00,
		Name:       "Mario Kart™ 8",
		Category:   "game",
		Region:     "USA",
		Version:    -1,
	})
	if err != nil {
		t.Fatalf("EnqueueDownload: %v", err)
	}
	mgr.Notify()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := st.GetDownloadJob(job.ID)
		if err == nil && cur.Status == store.DownloadStatusCompleted {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	cur, err := st.GetDownloadJob(job.ID)
	if err != nil || cur.Status != store.DownloadStatusCompleted {
		t.Fatalf("expected completed download job, got status=%s err=%v", cur.Status, err)
	}
	if cur.BytesTotal != 3072 {
		t.Errorf("expected 3072 bytes total, got %d", cur.BytesTotal)
	}

	// Verify automatic FTP job creation with FAT32-sanitized folder name.
	ftpJobs, err := st.ListFTPJobs()
	if err != nil || len(ftpJobs) != 1 {
		t.Fatalf("expected 1 auto-queued ftp job, got %d (err=%v)", len(ftpJobs), err)
	}
	if ftpJobs[0].Status != store.FTPStatusQueued {
		t.Errorf("expected ftp status queued, got %s", ftpJobs[0].Status)
	}
	if ftpJobs[0].RemoteFolder != "Mario Kart 8 [000500001010EC00]" {
		t.Errorf("unexpected FAT32 remote folder: %q", ftpJobs[0].RemoteFolder)
	}
	if ftpJobs[0].FilesTotal != 4 {
		t.Errorf("expected 4 files total, got %d", ftpJobs[0].FilesTotal)
	}
}
