package store

import (
	"path/filepath"
	"sync"
	"testing"
)

func TestStoreLifecycleAndWALConcurrency(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wiiu.db")

	webStore, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open webStore: %v", err)
	}
	defer webStore.Close()

	// Simulate second process (wiiu-ftp-worker) opening the exact same WAL SQLite DB.
	workerStore, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open workerStore: %v", err)
	}
	defer workerStore.Close()

	// Settings roundtrip
	cfg, err := webStore.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if cfg.DefaultRegion != "usa" || cfg.FTPDeleteAfterTransfer != false || !cfg.FTPAutoQueue {
		t.Fatalf("unexpected default settings: %+v", cfg)
	}
	cfg.FTPHost = "192.0.2.99"
	if err := webStore.SaveSettings(cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	cfg2, err := workerStore.GetSettings()
	if err != nil || cfg2.FTPHost != "192.0.2.99" {
		t.Fatalf("workerStore failed to see saved FTPHost: %+v, err=%v", cfg2, err)
	}

	// Download -> Complete -> Enqueue FTP -> Worker Claims & Completes
	dl, err := webStore.EnqueueDownload(EnqueueDownloadInput{
		TitleID:    "000500001010EC00",
		TitleIDNum: 0x000500001010EC00,
		Name:       "Mario Kart 8",
		Category:   "game",
		Region:     "USA",
		Version:    -1,
	})
	if err != nil {
		t.Fatalf("EnqueueDownload: %v", err)
	}

	claimed, ok, err := webStore.ClaimNextDownloadJob()
	if err != nil || !ok || claimed.ID != dl.ID {
		t.Fatalf("ClaimNextDownloadJob: ok=%v err=%v", ok, err)
	}
	if err := webStore.CompleteDownloadJob(dl.ID, 4096, "/tmp/wup", ""); err != nil {
		t.Fatalf("CompleteDownloadJob: %v", err)
	}

	ftpJob, err := webStore.EnqueueFTPJob(EnqueueFTPInput{
		DownloadJobID: dl.ID,
		TitleID:       dl.TitleID,
		TitleName:     dl.Name,
		LocalPath:     "/tmp/wup",
		RemoteFolder:  "Mario Kart 8 [000500001010EC00]",
		BytesTotal:    4096,
		FilesTotal:    3,
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}

	// Concurrent reads/writes across both handles
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = workerStore.UpdateWorkerHeartbeat(true, ftpJob.ID, "Uploading", true)
			_ = workerStore.UpdateFTPProgress(ftpJob.ID, 1, 3, "00000001.app", int64(i*100), 4096, 1200000)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, _ = webStore.ListLibrary()
			_, _ = webStore.GetWorkerState()
		}
	}()
	wg.Wait()

	claimedFTP, ok, err := workerStore.ClaimNextFTPJob()
	if err != nil || !ok || claimedFTP.ID != ftpJob.ID {
		t.Fatalf("ClaimNextFTPJob: ok=%v err=%v", ok, err)
	}
	if err := workerStore.CompleteFTPJob(ftpJob.ID, 3, 4096); err != nil {
		t.Fatalf("CompleteFTPJob: %v", err)
	}

	lib, err := webStore.ListLibrary()
	if err != nil || len(lib) != 1 {
		t.Fatalf("ListLibrary: len=%d err=%v", len(lib), err)
	}
	if lib[0].FTPStatus != FTPStatusTransferred {
		t.Fatalf("expected FTPStatus=%s, got %s", FTPStatusTransferred, lib[0].FTPStatus)
	}

	// Probe request/result flow
	if err := webStore.RequestFTPProbe("probe-1"); err != nil {
		t.Fatalf("RequestFTPProbe: %v", err)
	}
	pending, err := workerStore.GetPendingProbeRequest()
	if err != nil || pending != "probe-1" {
		t.Fatalf("GetPendingProbeRequest = %q, err=%v", pending, err)
	}
	if err := workerStore.SaveFTPProbeResult(FTPProbeResult{
		RequestID:    "probe-1",
		Success:      true,
		Host:         "192.0.2.99",
		Port:         21,
		DetectedPath: "/fs/vol/external01/install",
	}); err != nil {
		t.Fatalf("SaveFTPProbeResult: %v", err)
	}
	pending2, _ := workerStore.GetPendingProbeRequest()
	if pending2 != "" {
		t.Fatalf("expected no pending probe after saving result, got %q", pending2)
	}
}

func TestStoreSDStagedPushOutboxAndVAPID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v2.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Complete a download and confirm SD staging cross-referencing sets StagedOnSD=true.
	dl, _ := st.EnqueueDownload(EnqueueDownloadInput{
		TitleID:    "00050000101EC500",
		TitleIDNum: 0x00050000101EC500,
		Name:       "ACT IT OUT! A Game of Charades",
		Category:   "game",
		Region:     "USA",
	})
	_ = st.CompleteDownloadJob(dl.ID, 1024, "/tmp/wup/ACT IT OUT [00050000101EC500]", "")

	if err := st.SaveSDStagedSnapshot(SDStagedSnapshot{
		Folders: []SDStagedFolder{
			{Folder: "ACT IT OUT [00050000101EC500]", TitleID: "00050000101EC500"},
			{Folder: "PreExisting Game [0005000010101D00]", TitleID: "0005000010101D00"},
		},
		JunkFiles: []string{"._Planes Fire Rescue"},
	}); err != nil {
		t.Fatalf("SaveSDStagedSnapshot: %v", err)
	}
	if err := st.UpdateUSBFreeBytes(429496729600); err != nil {
		t.Fatalf("UpdateUSBFreeBytes: %v", err)
	}

	lib, err := st.ListLibrary()
	if err != nil || len(lib) != 1 {
		t.Fatalf("ListLibrary: len=%d err=%v", len(lib), err)
	}
	if !lib[0].StagedOnSD || lib[0].SDFolder != "ACT IT OUT [00050000101EC500]" {
		t.Fatalf("expected StagedOnSD=true, got %+v", lib[0])
	}

	ws, err := st.GetWorkerState()
	if err != nil {
		t.Fatalf("GetWorkerState: %v", err)
	}
	if len(ws.SDStaged) != 2 || ws.SDJunkCount != 1 || ws.USBFreeBytes != 429496729600 {
		t.Fatalf("unexpected worker state: %+v", ws)
	}

	// VAPID keys roundtrip
	if err := st.SaveVAPIDKeys(VAPIDKeys{PublicKey: "pub", PrivateKey: "priv", Subject: "mailto:test@local"}); err != nil {
		t.Fatalf("SaveVAPIDKeys: %v", err)
	}
	keys, ok, err := st.GetVAPIDKeys()
	if err != nil || !ok || keys.PublicKey != "pub" || keys.PrivateKey != "priv" {
		t.Fatalf("GetVAPIDKeys: ok=%v keys=%+v err=%v", ok, keys, err)
	}

	// Push subscriptions CRUD + outbox drain
	if err := st.UpsertPushSubscription(PushSubscription{
		Endpoint:  "https://push.example/1",
		P256DH:    "p256",
		Auth:      "auth",
		UserAgent: "iOS",
	}); err != nil {
		t.Fatalf("UpsertPushSubscription: %v", err)
	}
	if n, _ := st.CountPushSubscriptions(); n != 1 {
		t.Fatalf("expected 1 push subscription, got %d", n)
	}
	if err := st.EnqueueNotification("download_done", "Done", "Game ready", "dl-1", "/#library"); err != nil {
		t.Fatalf("EnqueueNotification: %v", err)
	}
	evts, err := st.ListUnsentNotifications(10)
	if err != nil || len(evts) != 1 || evts[0].EventType != "download_done" {
		t.Fatalf("ListUnsentNotifications: %+v err=%v", evts, err)
	}
	_ = st.MarkNotificationSent(evts[0].ID)
	evts2, _ := st.ListUnsentNotifications(10)
	if len(evts2) != 0 {
		t.Fatalf("expected 0 unsent notifications after marking sent, got %d", len(evts2))
	}

	// SD Action RPC roundtrip
	if err := st.RequestSDAction("sd-req-1", SDActionPayload{Action: "clean_sd_junk"}); err != nil {
		t.Fatalf("RequestSDAction: %v", err)
	}
	reqID, payload, err := st.GetPendingSDAction()
	if err != nil || reqID != "sd-req-1" || payload.Action != "clean_sd_junk" {
		t.Fatalf("GetPendingSDAction: id=%q payload=%+v err=%v", reqID, payload, err)
	}
	_ = st.SaveSDActionResult(ActionResult{RequestID: "sd-req-1", Success: true, Message: "Cleaned 1 file"})
	reqID2, _, _ := st.GetPendingSDAction()
	if reqID2 != "" {
		t.Fatalf("expected no pending SD action after saving result, got %q", reqID2)
	}
}

func TestStoreStorageSnapshotsUSBInventoryAndLowSpaceHysteresis(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "storage.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const GiB = uint64(1 << 30)
	srvDisk := ServerDiskUsage{WUPBytes: 12 * GiB, DecryptedBytes: 4 * GiB, DiskFreeBytes: 500 * GiB}

	// 1. Initial scan above 20 GB threshold -> no low-space alert, 2 installed titles saved.
	snap1, alerted, err := st.SaveWiiUStorageReport(StorageReportInput{
		Trigger:       "scan",
		TriggerLabel:  "Manual storage scan",
		USBTotalBytes: 500 * GiB,
		USBFreeBytes:  100 * GiB,
		SDTotalBytes:  128 * GiB,
		SDFreeBytes:   90 * GiB,
		Titles: []WiiUInstalledTitle{
			{TitleID: "000500001010EC00", Path: "/vol/storage_usb01/usr/title/00050000/1010ec00", SizeBytes: 5 * GiB},
			{TitleID: "0005000010145C00", Path: "/vol/storage_usb01/usr/title/00050000/10145c00", SizeBytes: 2 * GiB},
		},
	}, srvDisk)
	if err != nil || alerted || snap1.USBUsedBytes != 400*GiB || snap1.USBTitleCount != 2 {
		t.Fatalf("snap1 unexpected: snap=%+v alerted=%v err=%v", snap1, alerted, err)
	}

	// Owned union includes Wii U installed titles even without download_jobs rows!
	owned, err := st.ListOwnedTitleIDs()
	if err != nil || len(owned) != 2 {
		t.Fatalf("expected 2 owned title IDs from USB inventory, got %v err=%v", owned, err)
	}

	// 2. Drop below 20 GB free -> low-space alert fires ONCE.
	_, alerted2, err := st.SaveWiiUStorageReport(StorageReportInput{
		Trigger:       "install",
		TriggerLabel:  "Installed Xenoblade",
		USBTotalBytes: 500 * GiB,
		USBFreeBytes:  15 * GiB,
		SDTotalBytes:  128 * GiB,
		SDFreeBytes:   90 * GiB,
		Titles: []WiiUInstalledTitle{
			{TitleID: "000500001010EC00", Path: "/vol/storage_usb01/usr/title/00050000/1010ec00", SizeBytes: 5 * GiB},
		},
	}, srvDisk)
	if err != nil || !alerted2 {
		t.Fatalf("expected low-space alert on crossing below 20 GB; alerted=%v err=%v", alerted2, err)
	}

	// 3. Another scan still below threshold -> MUST NOT spam a duplicate alert.
	_, alerted3, _ := st.SaveWiiUStorageReport(StorageReportInput{
		Trigger:       "scan",
		USBTotalBytes: 500 * GiB,
		USBFreeBytes:  14 * GiB,
	}, srvDisk)
	if alerted3 {
		t.Fatalf("expected low-space hysteresis to prevent duplicate alert")
	}

	// 4. Free up space well above threshold + 2 GB -> resets hysteresis; dropping again re-alerts.
	_, alerted4, _ := st.SaveWiiUStorageReport(StorageReportInput{
		Trigger:       "uninstall",
		TriggerLabel:  "Uninstalled Xenoblade",
		USBTotalBytes: 500 * GiB,
		USBFreeBytes:  35 * GiB,
	}, srvDisk)
	if alerted4 {
		t.Fatalf("should not alert at 35 GB free")
	}

	snaps, err := st.ListStorageSnapshots(30)
	if err != nil || len(snaps) != 4 {
		t.Fatalf("expected 4 storage snapshots, got %d err=%v", len(snaps), err)
	}
}
