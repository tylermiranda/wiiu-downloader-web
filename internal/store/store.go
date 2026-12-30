package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	DownloadStatusQueued      = "queued"
	DownloadStatusDownloading = "downloading"
	DownloadStatusPaused      = "paused"
	DownloadStatusDecrypting  = "decrypting"
	DownloadStatusCompleted   = "completed"
	DownloadStatusFailed      = "failed"
	DownloadStatusCancelled   = "cancelled"

	FTPStatusNone         = "none"
	FTPStatusQueued       = "queued"
	FTPStatusTransferring = "transferring"
	FTPStatusTransferred  = "transferred"
	FTPStatusFailed       = "failed"
	FTPStatusCancelled    = "cancelled"

	InstallStatusNone        = "none"
	InstallStatusPending     = "pending"
	InstallStatusWaitingMenu = "waiting_menu"
	InstallStatusInstalling  = "installing"
	InstallStatusInstalled   = "installed"
	InstallStatusFailed      = "failed"
)

// Settings holds persisted user-configurable application, Wii U FTP, USB auto-install, and notification settings.
type Settings struct {
	DefaultRegion          string `json:"default_region"`
	DecryptAlso            bool   `json:"decrypt_also"`
	DeleteEncrypted        bool   `json:"delete_encrypted"`
	SuggestRelated         bool   `json:"suggest_related"`
	ContinueOnError        bool   `json:"continue_on_error"`
	FTPEnabled             bool   `json:"ftp_enabled"`
	FTPAutoQueue           bool   `json:"ftp_auto_queue"`
	FTPHost                string `json:"ftp_host"`
	FTPPort                int    `json:"ftp_port"`
	FTPUser                string `json:"ftp_user"`
	FTPPass                string `json:"ftp_pass"`
	FTPRemoteDir           string `json:"ftp_remote_dir"`
	FTPPollIntervalSec     int    `json:"ftp_poll_interval_sec"`
	FTPDeleteAfterTransfer bool   `json:"ftp_delete_after_transfer"`
	AutoInstallEnabled     bool   `json:"auto_install_enabled"`
	AutoInstallPerGame     bool   `json:"auto_install_per_game"`
	AutoInstallOnlyOnMenu  bool   `json:"auto_install_only_on_menu"`
	AutoInstallMenuIdleSec int    `json:"auto_install_menu_idle_sec"`
	AutoInstallDeleteSD    bool   `json:"auto_install_delete_sd"`
	WiiloadPort            int    `json:"wiiload_port"`
	CallbackURL            string `json:"callback_url"`
	NotifyDownloadDone     bool   `json:"notify_download_done"`
	NotifyFTPDone          bool   `json:"notify_ftp_done"`
	NotifyInstallDone      bool   `json:"notify_install_done"`
	NotifyErrors           bool   `json:"notify_errors"`
	NotifyLowSpace         bool   `json:"notify_low_space"`
	LowUSBAlertGB          int    `json:"low_usb_alert_gb"`
}

func DefaultSettings() Settings {
	return Settings{
		DefaultRegion:          "usa",
		DecryptAlso:            false,
		DeleteEncrypted:        false,
		SuggestRelated:         true,
		ContinueOnError:        true,
		FTPEnabled:             true,
		FTPAutoQueue:           true,
		FTPHost:                "",
		FTPPort:                21,
		FTPUser:                "anonymous",
		FTPPass:                "",
		FTPRemoteDir:           "/fs/vol/external01/install",
		FTPPollIntervalSec:     30,
		FTPDeleteAfterTransfer: false,
		AutoInstallEnabled:     true,
		AutoInstallPerGame:     true,
		AutoInstallOnlyOnMenu:  true,
		AutoInstallMenuIdleSec: 180,
		AutoInstallDeleteSD:    true,
		WiiloadPort:            4299,
		CallbackURL:            strings.TrimSpace(os.Getenv("CALLBACK_URL")),
		NotifyDownloadDone:     true,
		NotifyFTPDone:          true,
		NotifyInstallDone:      true,
		NotifyErrors:           true,
		NotifyLowSpace:         true,
		LowUSBAlertGB:          20,
	}
}

type DownloadJob struct {
	ID              int64   `json:"id"`
	TitleID         string  `json:"title_id"`
	TitleIDNum      uint64  `json:"title_id_num"`
	Name            string  `json:"name"`
	Category        string  `json:"category"`
	Region          string  `json:"region"`
	Version         int     `json:"version"`
	DecryptAlso     bool    `json:"decrypt_also"`
	DeleteEncrypted bool    `json:"delete_encrypted"`
	Status          string  `json:"status"`
	BytesDone       int64   `json:"bytes_done"`
	BytesTotal      int64   `json:"bytes_total"`
	SpeedBPS        int64   `json:"speed_bps"`
	CurrentFile     string  `json:"current_file"`
	DecryptPct      float64 `json:"decrypt_pct"`
	WUPPath         string  `json:"wup_path"`
	DecryptedPath   string  `json:"decrypted_path"`
	ErrorText       string  `json:"error_text"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	CompletedAt     string  `json:"completed_at"`
}

type FTPJob struct {
	ID                int64  `json:"id"`
	DownloadJobID     int64  `json:"download_job_id"`
	TitleID           string `json:"title_id"`
	TitleName         string `json:"title_name"`
	LocalPath         string `json:"local_path"`
	RemoteFolder      string `json:"remote_folder"`
	Status            string `json:"status"`
	FilesDone         int    `json:"files_done"`
	FilesTotal        int    `json:"files_total"`
	CurrentFile       string `json:"current_file"`
	BytesDone         int64  `json:"bytes_done"`
	BytesTotal        int64  `json:"bytes_total"`
	SpeedBPS          int64  `json:"speed_bps"`
	Attempts          int    `json:"attempts"`
	LastError         string `json:"last_error"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
	TransferredAt     string `json:"transferred_at"`
	InstallStatus     string `json:"install_status"`
	InstallBytesDone  int64  `json:"install_bytes_done"`
	InstallBytesTotal int64  `json:"install_bytes_total"`
	InstallError      string `json:"install_error"`
	InstalledAt       string `json:"installed_at"`
}

type LibraryItem struct {
	DownloadJob
	FTPJobID          int64  `json:"ftp_job_id"`
	FTPStatus         string `json:"ftp_status"`
	FTPFilesDone      int    `json:"ftp_files_done"`
	FTPFilesTotal     int    `json:"ftp_files_total"`
	FTPCurrentFile    string `json:"ftp_current_file"`
	FTPBytesDone      int64  `json:"ftp_bytes_done"`
	FTPBytesTotal     int64  `json:"ftp_bytes_total"`
	FTPSpeedBPS       int64  `json:"ftp_speed_bps"`
	FTPLastError      string `json:"ftp_last_error"`
	FTPTransferredAt  string `json:"ftp_transferred_at"`
	FTPRemoteFolder   string `json:"ftp_remote_folder"`
	InstallStatus     string `json:"install_status"`
	InstallBytesDone  int64  `json:"install_bytes_done"`
	InstallBytesTotal int64  `json:"install_bytes_total"`
	InstallError      string `json:"install_error"`
	InstalledAt       string `json:"installed_at"`
	WUPExists         bool   `json:"wup_exists"`
	DecryptedExists   bool   `json:"decrypted_exists"`
	StagedOnSD        bool   `json:"staged_on_sd"`
	SDFolder          string `json:"sd_folder,omitempty"`
}

type SDStagedFolder struct {
	Folder  string `json:"folder"`
	TitleID string `json:"title_id,omitempty"`
}

type SDStagedSnapshot struct {
	Folders   []SDStagedFolder `json:"folders"`
	JunkFiles []string         `json:"junk_files,omitempty"`
	ScannedAt string           `json:"scanned_at,omitempty"`
}

type UninstallTarget struct {
	TitleID string `json:"title_id"`
	Path    string `json:"path"`
	Name    string `json:"name"`
}

type SDActionPayload struct {
	Action       string            `json:"action"` // "install_sd_folders", "clean_sd_junk", "delete_sd_folder", "scan_storage", "uninstall_usb_titles"
	Folders      []string          `json:"folders,omitempty"`
	All          bool              `json:"all,omitempty"`
	TriggerLabel string            `json:"trigger_label,omitempty"`
	Uninstalls   []UninstallTarget `json:"uninstalls,omitempty"`
	RequestedAt  string            `json:"requested_at,omitempty"`
}

type StorageSnapshot struct {
	ID                  int64  `json:"id"`
	RecordedAt          string `json:"recorded_at"`
	Trigger             string `json:"trigger"`
	TriggerLabel        string `json:"trigger_label"`
	USBTotalBytes       uint64 `json:"usb_total_bytes"`
	USBFreeBytes        uint64 `json:"usb_free_bytes"`
	USBUsedBytes        uint64 `json:"usb_used_bytes"`
	SDTotalBytes        uint64 `json:"sd_total_bytes"`
	SDFreeBytes         uint64 `json:"sd_free_bytes"`
	SDUsedBytes         uint64 `json:"sd_used_bytes"`
	USBTitleCount        int    `json:"usb_title_count"`
	ServerWUPBytes       uint64 `json:"server_wup_bytes"`
	ServerDecryptedBytes uint64 `json:"server_decrypted_bytes"`
	ServerFilesBytes     uint64 `json:"server_files_bytes"`
	ServerFreeBytes      uint64 `json:"server_free_bytes"`
}

type WiiUInstalledTitle struct {
	TitleID   string `json:"title_id"`
	Path      string `json:"path"`
	AppType   uint32 `json:"app_type"`
	Version   uint16 `json:"version"`
	SizeBytes uint64 `json:"size_bytes"`
	Device    string `json:"device"`
	ScannedAt string `json:"scanned_at"`
}

type ServerDiskUsage struct {
	WUPBytes       uint64 `json:"wup_bytes"`
	DecryptedBytes uint64 `json:"decrypted_bytes"`
	FilesBytes     uint64 `json:"files_bytes"`
	TotalUsedBytes uint64 `json:"total_used_bytes"`
	DiskTotalBytes uint64 `json:"disk_total_bytes"`
	DiskFreeBytes  uint64 `json:"disk_free_bytes"`
}

type StorageReportInput struct {
	Trigger       string               `json:"trigger"`
	TriggerLabel  string               `json:"trigger_label"`
	USBTotalBytes uint64               `json:"usb_total_bytes"`
	USBFreeBytes  uint64               `json:"usb_free_bytes"`
	SDTotalBytes  uint64               `json:"sd_total_bytes"`
	SDFreeBytes   uint64               `json:"sd_free_bytes"`
	Titles        []WiiUInstalledTitle `json:"titles"`
}

type PushSubscription struct {
	ID        int64  `json:"id"`
	Endpoint  string `json:"endpoint"`
	P256DH    string `json:"p256dh"`
	Auth      string `json:"auth"`
	UserAgent string `json:"user_agent"`
	CreatedAt string `json:"created_at"`
}

type NotificationEvent struct {
	ID        int64  `json:"id"`
	EventType string `json:"event_type"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Tag       string `json:"tag"`
	URL       string `json:"url"`
	Sent      bool   `json:"sent"`
	CreatedAt string `json:"created_at"`
}

type VAPIDKeys struct {
	PublicKey  string `json:"public_key"`
	PrivateKey string `json:"private_key"`
	Subject    string `json:"subject"`
}

type FTPProbeResult struct {
	RequestID              string   `json:"request_id"`
	Success                bool     `json:"success"`
	Host                   string   `json:"host"`
	Port                   int      `json:"port"`
	LatencyMS              int64    `json:"latency_ms"`
	DetectedPath           string   `json:"detected_path,omitempty"`
	CheckedPaths           []string `json:"checked_paths,omitempty"`
	WiiloadInstalled       bool     `json:"wiiload_installed"`
	AutoInstallerInstalled bool     `json:"autoinstaller_installed"`
	AutoInstallerUpToDate  bool     `json:"autoinstaller_up_to_date"`
	OnWiiUMenu             bool     `json:"on_wiiu_menu"`
	Message                string   `json:"message"`
	CheckedAt              string   `json:"checked_at"`
}

type ActionResult struct {
	RequestID string `json:"request_id"`
	Success   bool   `json:"success"`
	Message   string `json:"message"`
	CheckedAt string `json:"checked_at"`
}

type WorkerState struct {
	WorkerAliveAt          string           `json:"worker_alive_at"`
	WorkerAlive            bool             `json:"worker_alive"`
	WiiUOnline             bool             `json:"wiiu_online"`
	WiiloadInstalled       bool             `json:"wiiload_installed"`
	AutoInstallerInstalled bool             `json:"autoinstaller_installed"`
	AutoInstallerUpToDate  bool             `json:"autoinstaller_up_to_date"`
	OnWiiUMenu             bool             `json:"on_wiiu_menu"`
	LastSeenAt           string           `json:"last_seen_at"`
	LastCheckAt          string           `json:"last_check_at"`
	ActiveFTPJobID       int64            `json:"active_ftp_job_id"`
	StatusMessage        string           `json:"status_message"`
	ProbeRequestID       string           `json:"probe_request_id"`
	ProbeResultJSON      string           `json:"-"`
	LastProbe            *FTPProbeResult  `json:"last_probe,omitempty"`
	InstallWiiloadReqID  string           `json:"-"`
	InstallWiiloadResult *ActionResult    `json:"last_wiiload_install,omitempty"`
	SDStaged             []SDStagedFolder `json:"sd_staged"`
	SDJunkCount          int              `json:"sd_junk_count"`
	SDJunkFiles          []string         `json:"sd_junk_files,omitempty"`
	SDScannedAt          string           `json:"sd_scanned_at,omitempty"`
	USBTotalBytes        uint64           `json:"usb_total_bytes"`
	USBFreeBytes         uint64           `json:"usb_free_bytes"`
	SDTotalBytes         uint64           `json:"sd_total_bytes"`
	SDFreeBytes          uint64           `json:"sd_free_bytes"`
	StorageScannedAt     string           `json:"storage_scanned_at,omitempty"`
	SDActionReqID        string           `json:"-"`
	LastSDAction         *ActionResult    `json:"last_sd_action,omitempty"`
	SyncPullSeenAt       string           `json:"sync_pull_seen_at,omitempty"`
	SyncPullActive       bool             `json:"sync_pull_active"`
}

type Store struct {
	db *sql.DB
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}

	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS download_jobs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		title_id TEXT NOT NULL,
		title_id_num INTEGER NOT NULL,
		name TEXT NOT NULL,
		category TEXT NOT NULL,
		region TEXT NOT NULL,
		version INTEGER NOT NULL DEFAULT -1,
		decrypt_also INTEGER NOT NULL DEFAULT 0,
		delete_encrypted INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL,
		bytes_done INTEGER NOT NULL DEFAULT 0,
		bytes_total INTEGER NOT NULL DEFAULT 0,
		speed_bps INTEGER NOT NULL DEFAULT 0,
		current_file TEXT NOT NULL DEFAULT '',
		decrypt_pct REAL NOT NULL DEFAULT 0,
		wup_path TEXT NOT NULL DEFAULT '',
		decrypted_path TEXT NOT NULL DEFAULT '',
		error_text TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		completed_at TEXT NOT NULL DEFAULT ''
	);

	CREATE INDEX IF NOT EXISTS idx_download_jobs_status ON download_jobs(status, id);
	CREATE INDEX IF NOT EXISTS idx_download_jobs_title_id ON download_jobs(title_id);

	CREATE TABLE IF NOT EXISTS ftp_jobs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		download_job_id INTEGER NOT NULL DEFAULT 0,
		title_id TEXT NOT NULL,
		title_name TEXT NOT NULL,
		local_path TEXT NOT NULL,
		remote_folder TEXT NOT NULL,
		status TEXT NOT NULL,
		files_done INTEGER NOT NULL DEFAULT 0,
		files_total INTEGER NOT NULL DEFAULT 0,
		current_file TEXT NOT NULL DEFAULT '',
		bytes_done INTEGER NOT NULL DEFAULT 0,
		bytes_total INTEGER NOT NULL DEFAULT 0,
		speed_bps INTEGER NOT NULL DEFAULT 0,
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		transferred_at TEXT NOT NULL DEFAULT ''
	);

	CREATE INDEX IF NOT EXISTS idx_ftp_jobs_status ON ftp_jobs(status, id);
	CREATE INDEX IF NOT EXISTS idx_ftp_jobs_dl ON ftp_jobs(download_job_id, id);

	CREATE TABLE IF NOT EXISTS worker_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		worker_alive_at TEXT NOT NULL DEFAULT '',
		wiiu_online INTEGER NOT NULL DEFAULT 0,
		last_seen_at TEXT NOT NULL DEFAULT '',
		last_check_at TEXT NOT NULL DEFAULT '',
		active_ftp_job_id INTEGER NOT NULL DEFAULT 0,
		status_message TEXT NOT NULL DEFAULT '',
		probe_request_id TEXT NOT NULL DEFAULT '',
		probe_result_json TEXT NOT NULL DEFAULT ''
	);

	INSERT OR IGNORE INTO worker_state (id, status_message) VALUES (1, 'Waiting for FTP worker...');

	CREATE TABLE IF NOT EXISTS title_sizes (
		title_id TEXT NOT NULL,
		version INTEGER NOT NULL,
		size_bytes INTEGER NOT NULL,
		fetched_at TEXT NOT NULL,
		PRIMARY KEY (title_id, version)
	);

	CREATE TABLE IF NOT EXISTS push_subscriptions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		endpoint TEXT NOT NULL UNIQUE,
		p256dh TEXT NOT NULL,
		auth TEXT NOT NULL,
		user_agent TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS notification_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_type TEXT NOT NULL,
		title TEXT NOT NULL,
		body TEXT NOT NULL,
		tag TEXT NOT NULL DEFAULT '',
		url TEXT NOT NULL DEFAULT '/',
		sent INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_notification_events_sent ON notification_events(sent, id);

	CREATE TABLE IF NOT EXISTS storage_snapshots (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		recorded_at TEXT NOT NULL,
		trigger TEXT NOT NULL DEFAULT 'scan',
		trigger_label TEXT NOT NULL DEFAULT '',
		usb_total_bytes INTEGER NOT NULL DEFAULT 0,
		usb_free_bytes INTEGER NOT NULL DEFAULT 0,
		usb_used_bytes INTEGER NOT NULL DEFAULT 0,
		sd_total_bytes INTEGER NOT NULL DEFAULT 0,
		sd_free_bytes INTEGER NOT NULL DEFAULT 0,
		sd_used_bytes INTEGER NOT NULL DEFAULT 0,
		usb_title_count INTEGER NOT NULL DEFAULT 0,
		tower_wup_bytes INTEGER NOT NULL DEFAULT 0,
		tower_decrypted_bytes INTEGER NOT NULL DEFAULT 0,
		tower_files_bytes INTEGER NOT NULL DEFAULT 0,
		tower_free_bytes INTEGER NOT NULL DEFAULT 0
	);

	CREATE INDEX IF NOT EXISTS idx_storage_snapshots_time ON storage_snapshots(recorded_at);

	CREATE TABLE IF NOT EXISTS wiiu_installed_titles (
		title_id TEXT PRIMARY KEY,
		path TEXT NOT NULL,
		app_type INTEGER NOT NULL DEFAULT 0,
		version INTEGER NOT NULL DEFAULT 0,
		size_bytes INTEGER NOT NULL DEFAULT 0,
		device TEXT NOT NULL DEFAULT 'usb',
		scanned_at TEXT NOT NULL
	);
	`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}

	// Idempotent column additions for live upgrades.
	alters := []struct {
		table string
		col   string
		def   string
	}{
		{"ftp_jobs", "install_status", "TEXT NOT NULL DEFAULT 'none'"},
		{"ftp_jobs", "install_bytes_done", "INTEGER NOT NULL DEFAULT 0"},
		{"ftp_jobs", "install_bytes_total", "INTEGER NOT NULL DEFAULT 0"},
		{"ftp_jobs", "install_error", "TEXT NOT NULL DEFAULT ''"},
		{"ftp_jobs", "installed_at", "TEXT NOT NULL DEFAULT ''"},
		{"worker_state", "wiiload_installed", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "autoinstaller_installed", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "autoinstaller_up_to_date", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "on_wiiu_menu", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "install_wiiload_req_id", "TEXT NOT NULL DEFAULT ''"},
		{"worker_state", "install_wiiload_res_json", "TEXT NOT NULL DEFAULT ''"},
		{"worker_state", "sd_staged_json", "TEXT NOT NULL DEFAULT '{}'"},
		{"worker_state", "usb_free_bytes", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "usb_total_bytes", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "sd_total_bytes", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "sd_free_bytes", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "storage_scanned_at", "TEXT NOT NULL DEFAULT ''"},
		{"worker_state", "low_usb_alert_sent", "INTEGER NOT NULL DEFAULT 0"},
		{"worker_state", "sd_action_req_id", "TEXT NOT NULL DEFAULT ''"},
		{"worker_state", "sd_action_payload_json", "TEXT NOT NULL DEFAULT ''"},
		{"worker_state", "sd_action_res_json", "TEXT NOT NULL DEFAULT ''"},
		{"worker_state", "sync_pull_seen_at", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, a := range alters {
		if err := s.ensureColumn(a.table, a.col, a.def); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureColumn(table, col, def string) error {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil && name == col {
			return nil
		}
	}
	_, err = s.db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, col, def))
	return err
}

func nowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// --- Settings ---

func (s *Store) GetSettings() (Settings, error) {
	cfg := DefaultSettings()
	var raw string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'app_settings'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	// Unmarshal onto DefaultSettings so newly introduced fields retain defaults on upgrade.
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return DefaultSettings(), nil
	}
	// Seamless upgrade from legacy "tower_callback_url" JSON key in existing DBs.
	if cfg.CallbackURL == "" {
		var legacy struct {
			LegacyCallbackURL string `json:"tower_callback_url"`
		}
		if json.Unmarshal([]byte(raw), &legacy) == nil && strings.TrimSpace(legacy.LegacyCallbackURL) != "" {
			cfg.CallbackURL = strings.TrimSpace(legacy.LegacyCallbackURL)
		}
	}
	if cfg.CallbackURL == "" {
		cfg.CallbackURL = strings.TrimSpace(os.Getenv("CALLBACK_URL"))
	}
	if cfg.FTPPort <= 0 {
		cfg.FTPPort = 21
	}
	if cfg.FTPPollIntervalSec < 5 {
		cfg.FTPPollIntervalSec = 5
	}
	if cfg.FTPRemoteDir == "" {
		cfg.FTPRemoteDir = "/fs/vol/external01/install"
	}
	if cfg.DefaultRegion == "" {
		cfg.DefaultRegion = "usa"
	}
	if cfg.WiiloadPort <= 0 {
		cfg.WiiloadPort = 4299
	}
	return cfg, nil
}

func (s *Store) SaveSettings(cfg Settings) error {
	if cfg.FTPPort <= 0 || cfg.FTPPort > 65535 {
		cfg.FTPPort = 21
	}
	if cfg.FTPPollIntervalSec < 5 {
		cfg.FTPPollIntervalSec = 5
	}
	if cfg.FTPRemoteDir == "" {
		cfg.FTPRemoteDir = "/fs/vol/external01/install"
	}
	if cfg.WiiloadPort <= 0 || cfg.WiiloadPort > 65535 {
		cfg.WiiloadPort = 4299
	}
	cfg.CallbackURL = strings.TrimSpace(cfg.CallbackURL)
	if cfg.CallbackURL == "" {
		cfg.CallbackURL = strings.TrimSpace(os.Getenv("CALLBACK_URL"))
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		INSERT INTO settings (key, value) VALUES ('app_settings', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, string(raw))
	return err
}

// --- Download Jobs ---

type EnqueueDownloadInput struct {
	TitleID         string
	TitleIDNum      uint64
	Name            string
	Category        string
	Region          string
	Version         int
	DecryptAlso     bool
	DeleteEncrypted bool
	BytesTotal      int64
}

func (s *Store) EnqueueDownload(in EnqueueDownloadInput) (DownloadJob, error) {
	if in.Version == 0 {
		in.Version = -1
	}
	now := nowISO()
	res, err := s.db.Exec(`
		INSERT INTO download_jobs (
			title_id, title_id_num, name, category, region, version,
			decrypt_also, delete_encrypted, status, bytes_total, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		in.TitleID, int64(in.TitleIDNum), in.Name, in.Category, in.Region, in.Version,
		boolToInt(in.DecryptAlso), boolToInt(in.DeleteEncrypted),
		DownloadStatusQueued, in.BytesTotal, now, now,
	)
	if err != nil {
		return DownloadJob{}, err
	}
	id, _ := res.LastInsertId()
	return s.GetDownloadJob(id)
}

func scanDownloadJob(row interface{ Scan(dest ...any) error }) (DownloadJob, error) {
	var j DownloadJob
	var tidNum int64
	var dec, del int
	err := row.Scan(
		&j.ID, &j.TitleID, &tidNum, &j.Name, &j.Category, &j.Region, &j.Version,
		&dec, &del, &j.Status, &j.BytesDone, &j.BytesTotal, &j.SpeedBPS,
		&j.CurrentFile, &j.DecryptPct, &j.WUPPath, &j.DecryptedPath, &j.ErrorText,
		&j.CreatedAt, &j.UpdatedAt, &j.CompletedAt,
	)
	if err != nil {
		return j, err
	}
	j.TitleIDNum = uint64(tidNum)
	j.DecryptAlso = dec != 0
	j.DeleteEncrypted = del != 0
	return j, nil
}

const downloadSelectCols = `
	id, title_id, title_id_num, name, category, region, version,
	decrypt_also, delete_encrypted, status, bytes_done, bytes_total, speed_bps,
	current_file, decrypt_pct, wup_path, decrypted_path, error_text,
	created_at, updated_at, completed_at
`

func (s *Store) GetDownloadJob(id int64) (DownloadJob, error) {
	row := s.db.QueryRow(`SELECT `+downloadSelectCols+` FROM download_jobs WHERE id = ?`, id)
	return scanDownloadJob(row)
}

func (s *Store) ListDownloadJobs() ([]DownloadJob, error) {
	rows, err := s.db.Query(`SELECT ` + downloadSelectCols + ` FROM download_jobs ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DownloadJob, 0)
	for rows.Next() {
		j, err := scanDownloadJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) ListQueueJobs() ([]DownloadJob, error) {
	rows, err := s.db.Query(`
		SELECT ` + downloadSelectCols + ` FROM download_jobs
		WHERE status IN ('downloading', 'paused', 'decrypting', 'queued', 'failed')
		ORDER BY CASE status
			WHEN 'downloading' THEN 0
			WHEN 'decrypting' THEN 1
			WHEN 'paused' THEN 2
			WHEN 'queued' THEN 3
			ELSE 4
		END, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DownloadJob, 0)
	for rows.Next() {
		j, err := scanDownloadJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) ClaimNextDownloadJob() (DownloadJob, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return DownloadJob{}, false, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+downloadSelectCols+` FROM download_jobs WHERE status = ? ORDER BY id ASC LIMIT 1`, DownloadStatusQueued)
	job, err := scanDownloadJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return DownloadJob{}, false, nil
	}
	if err != nil {
		return DownloadJob{}, false, err
	}

	now := nowISO()
	_, err = tx.Exec(`UPDATE download_jobs SET status = ?, error_text = '', updated_at = ? WHERE id = ?`, DownloadStatusDownloading, now, job.ID)
	if err != nil {
		return DownloadJob{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return DownloadJob{}, false, err
	}
	job.Status = DownloadStatusDownloading
	job.ErrorText = ""
	job.UpdatedAt = now
	return job, true, nil
}

func (s *Store) UpdateDownloadProgress(id int64, status string, bytesDone, bytesTotal, speedBPS int64, currentFile string, decryptPct float64) error {
	_, err := s.db.Exec(`
		UPDATE download_jobs
		SET status = ?, bytes_done = ?, bytes_total = ?, speed_bps = ?, current_file = ?, decrypt_pct = ?, updated_at = ?
		WHERE id = ?
	`, status, bytesDone, bytesTotal, speedBPS, currentFile, decryptPct, nowISO(), id)
	return err
}

func (s *Store) CompleteDownloadJob(id int64, bytesTotal int64, wupPath, decryptedPath string) error {
	now := nowISO()
	_, err := s.db.Exec(`
		UPDATE download_jobs
		SET status = ?, bytes_done = ?, bytes_total = ?, speed_bps = 0, current_file = '', decrypt_pct = CASE WHEN ? != '' THEN 100 ELSE decrypt_pct END,
		    wup_path = ?, decrypted_path = ?, error_text = '', updated_at = ?, completed_at = ?
		WHERE id = ?
	`, DownloadStatusCompleted, bytesTotal, bytesTotal, decryptedPath, wupPath, decryptedPath, now, now, id)
	return err
}

func (s *Store) UpdateDownloadDecryptedPath(id int64, decryptedPath string) error {
	_, err := s.db.Exec(`
		UPDATE download_jobs SET decrypted_path = ?, decrypt_pct = 100, updated_at = ? WHERE id = ?
	`, decryptedPath, nowISO(), id)
	return err
}

func (s *Store) FailDownloadJob(id int64, errText string) error {
	_, err := s.db.Exec(`
		UPDATE download_jobs SET status = ?, speed_bps = 0, error_text = ?, updated_at = ? WHERE id = ?
	`, DownloadStatusFailed, errText, nowISO(), id)
	return err
}

func (s *Store) CancelDownloadJob(id int64) error {
	_, err := s.db.Exec(`
		UPDATE download_jobs SET status = ?, speed_bps = 0, updated_at = ? WHERE id = ?
	`, DownloadStatusCancelled, nowISO(), id)
	return err
}

func (s *Store) RetryDownloadJob(id int64) error {
	_, err := s.db.Exec(`
		UPDATE download_jobs SET status = ?, error_text = '', speed_bps = 0, updated_at = ? WHERE id = ?
	`, DownloadStatusQueued, nowISO(), id)
	return err
}

func (s *Store) DeleteDownloadJob(id int64) error {
	_, err := s.db.Exec(`DELETE FROM ftp_jobs WHERE download_job_id = ?`, id)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM download_jobs WHERE id = ?`, id)
	return err
}

func (s *Store) ResetInterruptedDownloads() error {
	_, err := s.db.Exec(`
		UPDATE download_jobs
		SET status = ?, speed_bps = 0, updated_at = ?
		WHERE status IN ('downloading', 'paused', 'decrypting')
	`, DownloadStatusQueued, nowISO())
	return err
}

// --- FTP & USB Install Jobs ---

type EnqueueFTPInput struct {
	DownloadJobID int64
	TitleID       string
	TitleName     string
	LocalPath     string
	RemoteFolder  string
	BytesTotal    int64
	FilesTotal    int
}

func (s *Store) EnqueueFTPJob(in EnqueueFTPInput) (FTPJob, error) {
	now := nowISO()
	if in.DownloadJobID > 0 {
		var existingID int64
		err := s.db.QueryRow(`
			SELECT id FROM ftp_jobs WHERE download_job_id = ? AND status IN ('queued', 'transferring') LIMIT 1
		`, in.DownloadJobID).Scan(&existingID)
		if err == nil && existingID > 0 {
			return s.GetFTPJob(existingID)
		}
	}

	res, err := s.db.Exec(`
		INSERT INTO ftp_jobs (
			download_job_id, title_id, title_name, local_path, remote_folder,
			status, files_total, bytes_total, install_status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, in.DownloadJobID, in.TitleID, in.TitleName, in.LocalPath, in.RemoteFolder,
		FTPStatusQueued, in.FilesTotal, in.BytesTotal, InstallStatusNone, now, now)
	if err != nil {
		return FTPJob{}, err
	}
	id, _ := res.LastInsertId()
	return s.GetFTPJob(id)
}

const ftpSelectCols = `
	id, download_job_id, title_id, title_name, local_path, remote_folder,
	status, files_done, files_total, current_file, bytes_done, bytes_total,
	speed_bps, attempts, last_error, created_at, updated_at, transferred_at,
	install_status, install_bytes_done, install_bytes_total, install_error, installed_at
`

func scanFTPJob(row interface{ Scan(dest ...any) error }) (FTPJob, error) {
	var j FTPJob
	err := row.Scan(
		&j.ID, &j.DownloadJobID, &j.TitleID, &j.TitleName, &j.LocalPath, &j.RemoteFolder,
		&j.Status, &j.FilesDone, &j.FilesTotal, &j.CurrentFile, &j.BytesDone, &j.BytesTotal,
		&j.SpeedBPS, &j.Attempts, &j.LastError, &j.CreatedAt, &j.UpdatedAt, &j.TransferredAt,
		&j.InstallStatus, &j.InstallBytesDone, &j.InstallBytesTotal, &j.InstallError, &j.InstalledAt,
	)
	return j, err
}

func (s *Store) GetFTPJob(id int64) (FTPJob, error) {
	return scanFTPJob(s.db.QueryRow(`SELECT `+ftpSelectCols+` FROM ftp_jobs WHERE id = ?`, id))
}

func (s *Store) ListFTPJobs() ([]FTPJob, error) {
	rows, err := s.db.Query(`SELECT ` + ftpSelectCols + ` FROM ftp_jobs ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]FTPJob, 0)
	for rows.Next() {
		j, err := scanFTPJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) HasQueuedFTPJobs() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM ftp_jobs WHERE status = ?`, FTPStatusQueued).Scan(&n)
	return n > 0, err
}

func (s *Store) HasPendingInstallJobs() (bool, error) {
	var n int
	err := s.db.QueryRow(`
		SELECT COUNT(1) FROM ftp_jobs
		WHERE status = ? AND install_status IN (?, ?)
	`, FTPStatusTransferred, InstallStatusPending, InstallStatusWaitingMenu).Scan(&n)
	return n > 0, err
}

// HasActiveInstallJobs returns true when WiiUAutoInstaller is actively installing on the Wii U
// (with a recent updated_at heartbeat within staleWindow), preventing concurrent FTP SD thrashing.
func (s *Store) HasActiveInstallJobs(staleWindow time.Duration) (bool, error) {
	cutoff := time.Now().UTC().Add(-staleWindow).Format(time.RFC3339)
	var n int
	err := s.db.QueryRow(`
		SELECT COUNT(1) FROM ftp_jobs
		WHERE install_status = ? AND updated_at >= ?
	`, InstallStatusInstalling, cutoff).Scan(&n)
	return n > 0, err
}

// HasZeroProgressInstallingJobs returns true when one or more jobs were marked 'installing'
// after a wiiload push but have never reported any install byte progress yet.
func (s *Store) HasZeroProgressInstallingJobs() (bool, error) {
	var n int
	err := s.db.QueryRow(`
		SELECT COUNT(1) FROM ftp_jobs
		WHERE status = ? AND install_status = ? AND install_bytes_done = 0
	`, FTPStatusTransferred, InstallStatusInstalling).Scan(&n)
	return n > 0, err
}

// RecoverStaleInstallingJobs reverts orphaned 'installing' jobs back to 'waiting_menu' so
// they are never abandoned when wiiload fails to launch (e.g. Wii U sitting on User Select).
// When staleWindow > 0, only jobs with updated_at <= now-staleWindow are recovered;
// when staleWindow <= 0, all zero-progress 'installing' jobs are recovered immediately.
func (s *Store) RecoverStaleInstallingJobs(staleWindow time.Duration, reason string) (int64, error) {
	now := nowISO()
	var (
		res sql.Result
		err error
	)
	if staleWindow > 0 {
		cutoff := time.Now().UTC().Add(-staleWindow).Format(time.RFC3339)
		res, err = s.db.Exec(`
			UPDATE ftp_jobs
			SET install_status = ?, install_error = ?, updated_at = ?
			WHERE status = ? AND install_status = ? AND updated_at <= ?
		`, InstallStatusWaitingMenu, reason, now, FTPStatusTransferred, InstallStatusInstalling, cutoff)
	} else {
		res, err = s.db.Exec(`
			UPDATE ftp_jobs
			SET install_status = ?, install_error = ?, updated_at = ?
			WHERE status = ? AND install_status = ? AND install_bytes_done = 0
		`, InstallStatusWaitingMenu, reason, now, FTPStatusTransferred, InstallStatusInstalling)
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PendingInstallSummary returns the deduplicated count and total bytes of games currently staged
// on the Wii U SD card waiting to install to USB, plus an estimate of bytes uploaded since the
// last live SD storage scan (to guard against filling the SD card between scans).
func (s *Store) PendingInstallSummary() (count int, totalBytes int64, uploadedSinceScan int64, err error) {
	err = s.db.QueryRow(`
		SELECT COUNT(1), COALESCE(SUM(sz), 0)
		FROM (
			SELECT LOWER(remote_folder) AS rf, MAX(bytes_total) AS sz
			FROM ftp_jobs
			WHERE status = ? AND install_status IN (?, ?, ?)
			GROUP BY LOWER(remote_folder)
		)
	`, FTPStatusTransferred, InstallStatusPending, InstallStatusWaitingMenu, InstallStatusInstalling).Scan(&count, &totalBytes)
	if err != nil {
		return 0, 0, 0, err
	}

	var scannedAt string
	_ = s.db.QueryRow(`SELECT storage_scanned_at FROM worker_state WHERE id = 1`).Scan(&scannedAt)
	if scannedAt != "" {
		_ = s.db.QueryRow(`
			SELECT COALESCE(SUM(done_sz), 0)
			FROM (
				SELECT LOWER(remote_folder) AS rf, MAX(bytes_done) AS done_sz
				FROM ftp_jobs
				WHERE install_status != ?
				  AND status IN (?, ?, ?, ?)
				  AND bytes_done > 0
				  AND updated_at > ?
				GROUP BY LOWER(remote_folder)
			)
		`, InstallStatusInstalled, FTPStatusTransferred, FTPStatusTransferring, FTPStatusFailed, FTPStatusQueued, scannedAt).Scan(&uploadedSinceScan)
	}
	return count, totalBytes, uploadedSinceScan, nil
}

// PeekNextQueuedFTPJob returns the next queued FTP job without claiming it.
func (s *Store) PeekNextQueuedFTPJob() (FTPJob, bool, error) {
	row := s.db.QueryRow(`SELECT `+ftpSelectCols+` FROM ftp_jobs WHERE status = ? ORDER BY id ASC LIMIT 1`, FTPStatusQueued)
	job, err := scanFTPJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FTPJob{}, false, nil
	}
	if err != nil {
		return FTPJob{}, false, err
	}
	return job, true, nil
}

func (s *Store) ListPendingInstallJobs() ([]FTPJob, error) {
	rows, err := s.db.Query(`
		SELECT `+ftpSelectCols+` FROM ftp_jobs
		WHERE status = ? AND install_status IN (?, ?)
		ORDER BY id ASC
	`, FTPStatusTransferred, InstallStatusPending, InstallStatusWaitingMenu)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]FTPJob, 0)
	for rows.Next() {
		j, err := scanFTPJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) ClaimNextFTPJob() (FTPJob, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return FTPJob{}, false, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+ftpSelectCols+` FROM ftp_jobs WHERE status = ? ORDER BY id ASC LIMIT 1`, FTPStatusQueued)
	job, err := scanFTPJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FTPJob{}, false, nil
	}
	if err != nil {
		return FTPJob{}, false, err
	}

	now := nowISO()
	_, err = tx.Exec(`
		UPDATE ftp_jobs
		SET status = ?, attempts = attempts + 1, last_error = '', updated_at = ?
		WHERE id = ?
	`, FTPStatusTransferring, now, job.ID)
	if err != nil {
		return FTPJob{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return FTPJob{}, false, err
	}
	job.Status = FTPStatusTransferring
	job.Attempts++
	job.LastError = ""
	job.UpdatedAt = now
	return job, true, nil
}

func (s *Store) UpdateFTPProgress(id int64, filesDone, filesTotal int, currentFile string, bytesDone, bytesTotal, speedBPS int64) error {
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET files_done = ?, files_total = ?, current_file = ?, bytes_done = ?, bytes_total = ?, speed_bps = ?, updated_at = ?
		WHERE id = ?
	`, filesDone, filesTotal, currentFile, bytesDone, bytesTotal, speedBPS, nowISO(), id)
	return err
}

// UpdateDirectHTTPSyncProgress records live telemetry from WiiUAutoInstaller's Direct HTTP Pull
// and heals status=queued -> transferring (clearing any stale FTP error) if a server/worker restart happened mid-pull.
func (s *Store) UpdateDirectHTTPSyncProgress(id int64, filesDone, filesTotal int, currentFile string, bytesDone, bytesTotal, speedBPS int64) error {
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET status = CASE WHEN status = ? THEN ? ELSE status END,
		    files_done = ?, files_total = ?, current_file = ?, bytes_done = ?, bytes_total = ?, speed_bps = ?,
		    last_error = '', updated_at = ?
		WHERE id = ? AND status IN (?, ?)
	`, FTPStatusQueued, FTPStatusTransferring, filesDone, filesTotal, currentFile, bytesDone, bytesTotal, speedBPS, nowISO(), id, FTPStatusQueued, FTPStatusTransferring)
	return err
}

func (s *Store) CompleteFTPJob(id int64, filesTotal int, bytesTotal int64, queueAutoInstall ...bool) error {
	now := nowISO()
	instStatus := InstallStatusNone
	if len(queueAutoInstall) > 0 && queueAutoInstall[0] {
		instStatus = InstallStatusPending
	}
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET status = ?, files_done = ?, files_total = ?, current_file = '',
		    bytes_done = ?, bytes_total = ?, speed_bps = 0, last_error = '',
		    install_status = ?, install_error = '', install_bytes_done = 0, install_bytes_total = ?,
		    updated_at = ?, transferred_at = ?
		WHERE id = ?
	`, FTPStatusTransferred, filesTotal, filesTotal, bytesTotal, bytesTotal, instStatus, bytesTotal, now, now, id)
	return err
}

func (s *Store) QueueManualUSBInstall(downloadJobID int64) (FTPJob, error) {
	var id int64
	err := s.db.QueryRow(`
		SELECT id FROM ftp_jobs WHERE download_job_id = ? AND status = ? ORDER BY id DESC LIMIT 1
	`, downloadJobID, FTPStatusTransferred).Scan(&id)
	if err != nil {
		return FTPJob{}, fmt.Errorf("title must be transferred to Wii U SD card before installing to USB")
	}
	_, err = s.db.Exec(`
		UPDATE ftp_jobs
		SET install_status = ?, install_error = '', install_bytes_done = 0, updated_at = ?
		WHERE id = ?
	`, InstallStatusPending, nowISO(), id)
	if err != nil {
		return FTPJob{}, err
	}
	return s.GetFTPJob(id)
}

func (s *Store) UpdateInstallStatus(ftpJobID int64, status string, bytesDone, bytesTotal int64, errText string) error {
	now := nowISO()
	installedAt := ""
	if status == InstallStatusInstalled {
		installedAt = now
	}
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET install_status = ?,
		    install_bytes_done = CASE WHEN ? > 0 OR ? = 'installed' THEN ? ELSE install_bytes_done END,
		    install_bytes_total = CASE WHEN ? > 0 THEN ? ELSE install_bytes_total END,
		    install_error = ?,
		    installed_at = CASE WHEN ? != '' THEN ? ELSE installed_at END,
		    updated_at = ?
		WHERE id = ?
	`, status, bytesDone, status, bytesDone, bytesTotal, bytesTotal, errText, installedAt, installedAt, now, ftpJobID)
	return err
}

func (s *Store) ReportInstallProgress(ftpJobID int64, remoteFolder, status string, bytesDone, bytesTotal int64, errText string) error {
	if ftpJobID <= 0 && remoteFolder != "" {
		_ = s.db.QueryRow(`SELECT id FROM ftp_jobs WHERE remote_folder = ? ORDER BY id DESC LIMIT 1`, remoteFolder).Scan(&ftpJobID)
	}
	if ftpJobID <= 0 {
		return nil
	}
	if err := s.UpdateInstallStatus(ftpJobID, status, bytesDone, bytesTotal, errText); err != nil {
		return err
	}
	// If duplicate FTP jobs exist for the same SD folder, mark them installed together so
	// the folder isn't re-queued after WiiUAutoInstaller deletes it from SD.
	if status == InstallStatusInstalled && remoteFolder != "" {
		now := nowISO()
		_, _ = s.db.Exec(`
			UPDATE ftp_jobs
			SET install_status = ?, install_error = '', installed_at = CASE WHEN installed_at = '' THEN ? ELSE installed_at END, updated_at = ?
			WHERE LOWER(remote_folder) = LOWER(?) AND install_status != ?
		`, InstallStatusInstalled, now, now, remoteFolder, InstallStatusInstalled)
	}
	return nil
}

func (s *Store) RequeueFTPJob(id int64, reason string) error {
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET status = ?, speed_bps = 0, last_error = ?, updated_at = ?
		WHERE id = ? AND status = ?
	`, FTPStatusQueued, reason, nowISO(), id, FTPStatusTransferring)
	return err
}

func (s *Store) FailFTPJob(id int64, errText string) error {
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET status = ?, speed_bps = 0, last_error = ?, updated_at = ?
		WHERE id = ?
	`, FTPStatusFailed, errText, nowISO(), id)
	return err
}

func (s *Store) RetryFTPJob(id int64) error {
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET status = ?, last_error = '', speed_bps = 0, updated_at = ?
		WHERE id = ?
	`, FTPStatusQueued, nowISO(), id)
	return err
}

func (s *Store) CancelFTPJob(id int64) error {
	_, err := s.db.Exec(`
		UPDATE ftp_jobs
		SET status = ?, speed_bps = 0, updated_at = ?
		WHERE id = ?
	`, FTPStatusCancelled, nowISO(), id)
	return err
}

func (s *Store) ResetInterruptedFTPJobs() error {
	_, err := s.db.Exec(`
		UPDATE ftp_jobs SET status = ?, speed_bps = 0, updated_at = ? WHERE status = ?
	`, FTPStatusQueued, nowISO(), FTPStatusTransferring)
	return err
}

// --- Library View ---

func (s *Store) ListOwnedTitleIDs() (map[string]struct{}, error) {
	rows, err := s.db.Query(`
		SELECT DISTINCT UPPER(title_id) FROM download_jobs
		WHERE status IN ('completed', 'downloading', 'queued', 'paused', 'decrypting')
		UNION
		SELECT DISTINCT UPPER(title_id) FROM wiiu_installed_titles
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err == nil && tid != "" {
			out[tid] = struct{}{}
		}
	}
	return out, rows.Err()
}

func (s *Store) ListInstalledTitleIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT UPPER(title_id) FROM wiiu_installed_titles ORDER BY title_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err == nil && tid != "" {
			out = append(out, tid)
		}
	}
	return out, rows.Err()
}

func (s *Store) ClearDownloadLocalPaths(id int64, clearWUP, clearDecrypted bool) error {
	now := nowISO()
	if clearWUP && clearDecrypted {
		_, err := s.db.Exec(`UPDATE download_jobs SET wup_path = '', decrypted_path = '', updated_at = ? WHERE id = ?`, now, id)
		return err
	}
	if clearWUP {
		_, err := s.db.Exec(`UPDATE download_jobs SET wup_path = '', updated_at = ? WHERE id = ?`, now, id)
		return err
	}
	if clearDecrypted {
		_, err := s.db.Exec(`UPDATE download_jobs SET decrypted_path = '', updated_at = ? WHERE id = ?`, now, id)
		return err
	}
	return nil
}

func (s *Store) ListLibrary() ([]LibraryItem, error) {
	sdSnap, _ := s.GetSDStagedSnapshot()
	stagedByFolder := make(map[string]string, len(sdSnap.Folders))
	stagedByTID := make(map[string]string, len(sdSnap.Folders))
	for _, sf := range sdSnap.Folders {
		if sf.Folder != "" {
			stagedByFolder[strings.ToLower(sf.Folder)] = sf.Folder
		}
		if sf.TitleID != "" {
			stagedByTID[strings.ToUpper(sf.TitleID)] = sf.Folder
		}
	}

	rows, err := s.db.Query(`
		SELECT
			d.id, d.title_id, d.title_id_num, d.name, d.category, d.region, d.version,
			d.decrypt_also, d.delete_encrypted, d.status, d.bytes_done, d.bytes_total, d.speed_bps,
			d.current_file, d.decrypt_pct, d.wup_path, d.decrypted_path, d.error_text,
			d.created_at, d.updated_at, d.completed_at,
			COALESCE(f.id, 0), COALESCE(f.status, 'none'), COALESCE(f.files_done, 0),
			COALESCE(f.files_total, 0), COALESCE(f.current_file, ''),
			COALESCE(f.bytes_done, 0), COALESCE(f.bytes_total, 0), COALESCE(f.speed_bps, 0),
			COALESCE(f.last_error, ''), COALESCE(f.transferred_at, ''), COALESCE(f.remote_folder, ''),
			COALESCE(f.install_status, 'none'), COALESCE(f.install_bytes_done, 0),
			COALESCE(f.install_bytes_total, 0), COALESCE(f.install_error, ''), COALESCE(f.installed_at, '')
		FROM download_jobs d
		LEFT JOIN ftp_jobs f ON f.id = (
			SELECT f2.id FROM ftp_jobs f2
			WHERE f2.download_job_id = d.id
			ORDER BY f2.id DESC LIMIT 1
		)
		WHERE d.status = 'completed'
		ORDER BY d.completed_at DESC, d.id DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]LibraryItem, 0)
	for rows.Next() {
		var item LibraryItem
		var tidNum int64
		var dec, del int
		err := rows.Scan(
			&item.ID, &item.TitleID, &tidNum, &item.Name, &item.Category, &item.Region, &item.Version,
			&dec, &del, &item.Status, &item.BytesDone, &item.BytesTotal, &item.SpeedBPS,
			&item.CurrentFile, &item.DecryptPct, &item.WUPPath, &item.DecryptedPath, &item.ErrorText,
			&item.CreatedAt, &item.UpdatedAt, &item.CompletedAt,
			&item.FTPJobID, &item.FTPStatus, &item.FTPFilesDone,
			&item.FTPFilesTotal, &item.FTPCurrentFile,
			&item.FTPBytesDone, &item.FTPBytesTotal, &item.FTPSpeedBPS,
			&item.FTPLastError, &item.FTPTransferredAt, &item.FTPRemoteFolder,
			&item.InstallStatus, &item.InstallBytesDone,
			&item.InstallBytesTotal, &item.InstallError, &item.InstalledAt,
		)
		if err != nil {
			return nil, err
		}
		item.TitleIDNum = uint64(tidNum)
		item.DecryptAlso = dec != 0
		item.DeleteEncrypted = del != 0
		if item.WUPPath != "" {
			if st, err := os.Stat(item.WUPPath); err == nil && st.IsDir() {
				item.WUPExists = true
			}
		}
		if item.DecryptedPath != "" {
			if st, err := os.Stat(item.DecryptedPath); err == nil && st.IsDir() {
				item.DecryptedExists = true
			}
		}
		// Match live Wii U SD card /install/ folders against this library item.
		if item.FTPRemoteFolder != "" {
			if f, ok := stagedByFolder[strings.ToLower(item.FTPRemoteFolder)]; ok {
				item.StagedOnSD = true
				item.SDFolder = f
			}
		}
		if !item.StagedOnSD && item.WUPPath != "" {
			if f, ok := stagedByFolder[strings.ToLower(filepath.Base(item.WUPPath))]; ok {
				item.StagedOnSD = true
				item.SDFolder = f
			}
		}
		if !item.StagedOnSD && item.TitleID != "" {
			if f, ok := stagedByTID[strings.ToUpper(item.TitleID)]; ok {
				item.StagedOnSD = true
				item.SDFolder = f
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// --- Worker State, Probes, SD Staging & Wiiload Setup ---

func (s *Store) GetWorkerState() (WorkerState, error) {
	var ws WorkerState
	var online, wiiloadInst, autoInst, autoUpToDate, onMenu int
	var wiiloadResJSON, sdStagedJSON, sdActionResJSON string
	var usbFree, usbTotal, sdTotal, sdFree int64
	err := s.db.QueryRow(`
		SELECT worker_alive_at, wiiu_online, wiiload_installed, autoinstaller_installed, autoinstaller_up_to_date, on_wiiu_menu,
		       last_seen_at, last_check_at, active_ftp_job_id, status_message,
		       probe_request_id, probe_result_json, install_wiiload_req_id, install_wiiload_res_json,
		       sd_staged_json, usb_free_bytes, usb_total_bytes, sd_total_bytes, sd_free_bytes, storage_scanned_at,
		       sd_action_req_id, sd_action_res_json, sync_pull_seen_at
		FROM worker_state WHERE id = 1
	`).Scan(
		&ws.WorkerAliveAt, &online, &wiiloadInst, &autoInst, &autoUpToDate, &onMenu,
		&ws.LastSeenAt, &ws.LastCheckAt, &ws.ActiveFTPJobID, &ws.StatusMessage,
		&ws.ProbeRequestID, &ws.ProbeResultJSON, &ws.InstallWiiloadReqID, &wiiloadResJSON,
		&sdStagedJSON, &usbFree, &usbTotal, &sdTotal, &sdFree, &ws.StorageScannedAt,
		&ws.SDActionReqID, &sdActionResJSON, &ws.SyncPullSeenAt,
	)
	if err != nil {
		return ws, err
	}
	ws.WiiUOnline = online != 0
	ws.WiiloadInstalled = wiiloadInst != 0
	ws.AutoInstallerInstalled = autoInst != 0
	ws.AutoInstallerUpToDate = autoUpToDate != 0
	ws.OnWiiUMenu = onMenu != 0
	if usbFree > 0 {
		ws.USBFreeBytes = uint64(usbFree)
	}
	if usbTotal > 0 {
		ws.USBTotalBytes = uint64(usbTotal)
	}
	if sdTotal > 0 {
		ws.SDTotalBytes = uint64(sdTotal)
	}
	if sdFree > 0 {
		ws.SDFreeBytes = uint64(sdFree)
	}
	ws.SDStaged = make([]SDStagedFolder, 0)
	if sdStagedJSON != "" {
		var snap SDStagedSnapshot
		if err := json.Unmarshal([]byte(sdStagedJSON), &snap); err == nil {
			if snap.Folders != nil {
				ws.SDStaged = snap.Folders
			}
			ws.SDJunkFiles = snap.JunkFiles
			ws.SDJunkCount = len(snap.JunkFiles)
			ws.SDScannedAt = snap.ScannedAt
		}
	}
	if ws.WorkerAliveAt != "" {
		if t, err := time.Parse(time.RFC3339, ws.WorkerAliveAt); err == nil {
			ws.WorkerAlive = time.Since(t) < 90*time.Second
		}
	}
	if ws.SyncPullSeenAt != "" {
		if t, err := time.Parse(time.RFC3339, ws.SyncPullSeenAt); err == nil {
			ws.SyncPullActive = time.Since(t) < 35*time.Second
		}
	}
	if ws.ProbeResultJSON != "" {
		var p FTPProbeResult
		if err := json.Unmarshal([]byte(ws.ProbeResultJSON), &p); err == nil {
			ws.LastProbe = &p
		}
	}
	if wiiloadResJSON != "" {
		var r ActionResult
		if err := json.Unmarshal([]byte(wiiloadResJSON), &r); err == nil {
			ws.InstallWiiloadResult = &r
		}
	}
	if sdActionResJSON != "" {
		var r ActionResult
		if err := json.Unmarshal([]byte(sdActionResJSON), &r); err == nil {
			ws.LastSDAction = &r
		}
	}
	return ws, nil
}

func (s *Store) UpdateWorkerHeartbeat(wiiuOnline bool, activeFTPJobID int64, statusMsg string, checkHappened bool) error {
	now := nowISO()
	lastSeenExpr := "last_seen_at"
	if wiiuOnline {
		lastSeenExpr = "'" + now + "'"
	}
	lastCheckExpr := "last_check_at"
	if checkHappened {
		lastCheckExpr = "'" + now + "'"
	}
	q := fmt.Sprintf(`
		UPDATE worker_state
		SET worker_alive_at = ?, wiiu_online = ?, last_seen_at = %s, last_check_at = %s,
		    active_ftp_job_id = ?, status_message = ?
		WHERE id = 1
	`, lastSeenExpr, lastCheckExpr)
	_, err := s.db.Exec(q, now, boolToInt(wiiuOnline), activeFTPJobID, statusMsg)
	return err
}

func (s *Store) UpdateWorkerCapabilities(wiiloadInstalled, autoInstallerInstalled, autoInstallerUpToDate, onWiiUMenu bool) error {
	_, err := s.db.Exec(`
		UPDATE worker_state
		SET wiiload_installed = ?, autoinstaller_installed = ?, autoinstaller_up_to_date = ?, on_wiiu_menu = ?
		WHERE id = 1
	`, boolToInt(wiiloadInstalled), boolToInt(autoInstallerInstalled), boolToInt(autoInstallerUpToDate), boolToInt(onWiiUMenu))
	return err
}

// TouchSyncPullHeartbeat records live direct-HTTP Keep-Awake Sync Mode activity from WiiUAutoInstaller.
func (s *Store) TouchSyncPullHeartbeat(activeFTPJobID int64, statusMsg string) error {
	now := nowISO()
	_, err := s.db.Exec(`
		UPDATE worker_state
		SET sync_pull_seen_at = ?, wiiu_online = 1, on_wiiu_menu = 1,
		    last_seen_at = ?, last_check_at = ?, active_ftp_job_id = ?, status_message = ?
		WHERE id = 1
	`, now, now, now, activeFTPJobID, statusMsg)
	return err
}

// IsSyncPullActive returns true when WiiUAutoInstaller recently polled /api/sync/* directly over HTTP.
func (s *Store) IsSyncPullActive(window time.Duration) bool {
	var seenAt string
	if err := s.db.QueryRow(`SELECT sync_pull_seen_at FROM worker_state WHERE id = 1`).Scan(&seenAt); err != nil || seenAt == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, seenAt)
	if err != nil {
		return false
	}
	return time.Since(t) < window
}

// SetSyncPullSeenAtForTest overrides sync_pull_seen_at for deterministic unit tests.
func (s *Store) SetSyncPullSeenAtForTest(t time.Time) error {
	_, err := s.db.Exec(`UPDATE worker_state SET sync_pull_seen_at = ? WHERE id = 1`, t.UTC().Format(time.RFC3339))
	return err
}

// HasActiveDownloadJobs returns true if any NUS download is queued, downloading, decrypting, or paused.
func (s *Store) HasActiveDownloadJobs() (bool, error) {
	var n int
	err := s.db.QueryRow(`
		SELECT COUNT(1) FROM download_jobs
		WHERE status IN (?, ?, ?, ?)
	`, DownloadStatusQueued, DownloadStatusDownloading, DownloadStatusDecrypting, DownloadStatusPaused).Scan(&n)
	return n > 0, err
}

func (s *Store) RequestFTPProbe(reqID string) error {
	_, err := s.db.Exec(`UPDATE worker_state SET probe_request_id = ? WHERE id = 1`, reqID)
	return err
}

func (s *Store) GetPendingProbeRequest() (string, error) {
	var reqID, resJSON string
	err := s.db.QueryRow(`SELECT probe_request_id, probe_result_json FROM worker_state WHERE id = 1`).Scan(&reqID, &resJSON)
	if err != nil || reqID == "" {
		return "", err
	}
	if resJSON != "" {
		var p FTPProbeResult
		if json.Unmarshal([]byte(resJSON), &p) == nil && p.RequestID == reqID {
			return "", nil
		}
	}
	return reqID, nil
}

func (s *Store) SaveFTPProbeResult(res FTPProbeResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE worker_state SET probe_result_json = ? WHERE id = 1`, string(raw))
	return err
}

func (s *Store) RequestWiiloadPluginInstall(reqID string) error {
	_, err := s.db.Exec(`UPDATE worker_state SET install_wiiload_req_id = ? WHERE id = 1`, reqID)
	return err
}

func (s *Store) GetPendingWiiloadInstallRequest() (string, error) {
	var reqID, resJSON string
	err := s.db.QueryRow(`SELECT install_wiiload_req_id, install_wiiload_res_json FROM worker_state WHERE id = 1`).Scan(&reqID, &resJSON)
	if err != nil || reqID == "" {
		return "", err
	}
	if resJSON != "" {
		var r ActionResult
		if json.Unmarshal([]byte(resJSON), &r) == nil && r.RequestID == reqID {
			return "", nil
		}
	}
	return reqID, nil
}

func (s *Store) SaveWiiloadInstallResult(res ActionResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE worker_state SET install_wiiload_res_json = ? WHERE id = 1`, string(raw))
	return err
}

// --- Cached Title Sizes ---

func (s *Store) GetCachedTitleSize(titleID string, version int) (uint64, bool, error) {
	var size int64
	err := s.db.QueryRow(`SELECT size_bytes FROM title_sizes WHERE title_id = ? AND version = ?`, titleID, version).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return uint64(size), true, nil
}

func (s *Store) SaveCachedTitleSize(titleID string, version int, size uint64) error {
	_, err := s.db.Exec(`
		INSERT INTO title_sizes (title_id, version, size_bytes, fetched_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(title_id, version) DO UPDATE SET size_bytes = excluded.size_bytes, fetched_at = excluded.fetched_at
	`, titleID, version, int64(size), nowISO())
	return err
}

// --- SD Staging Snapshot, USB Free Space & Direct SD Actions ---

func (s *Store) SaveSDStagedSnapshot(snap SDStagedSnapshot) error {
	if snap.Folders == nil {
		snap.Folders = make([]SDStagedFolder, 0)
	}
	if snap.ScannedAt == "" {
		snap.ScannedAt = nowISO()
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE worker_state SET sd_staged_json = ? WHERE id = 1`, string(raw))
	return err
}

func (s *Store) GetSDStagedSnapshot() (SDStagedSnapshot, error) {
	var raw string
	err := s.db.QueryRow(`SELECT sd_staged_json FROM worker_state WHERE id = 1`).Scan(&raw)
	if err != nil {
		return SDStagedSnapshot{Folders: make([]SDStagedFolder, 0)}, err
	}
	var snap SDStagedSnapshot
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &snap)
	}
	if snap.Folders == nil {
		snap.Folders = make([]SDStagedFolder, 0)
	}
	return snap, nil
}

func (s *Store) UpdateUSBFreeBytes(freeBytes uint64) error {
	_, err := s.db.Exec(`UPDATE worker_state SET usb_free_bytes = ? WHERE id = 1`, int64(freeBytes))
	return err
}

func (s *Store) RequestSDAction(reqID string, payload SDActionPayload) error {
	if payload.RequestedAt == "" {
		payload.RequestedAt = nowISO()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		UPDATE worker_state SET sd_action_req_id = ?, sd_action_payload_json = ? WHERE id = 1
	`, reqID, string(raw))
	return err
}

func (s *Store) GetPendingSDAction() (string, SDActionPayload, error) {
	var reqID, payloadJSON, resJSON string
	err := s.db.QueryRow(`
		SELECT sd_action_req_id, sd_action_payload_json, sd_action_res_json FROM worker_state WHERE id = 1
	`).Scan(&reqID, &payloadJSON, &resJSON)
	if err != nil || reqID == "" {
		return "", SDActionPayload{}, err
	}
	if resJSON != "" {
		var r ActionResult
		if json.Unmarshal([]byte(resJSON), &r) == nil && r.RequestID == reqID {
			return "", SDActionPayload{}, nil
		}
	}
	var payload SDActionPayload
	if payloadJSON != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &payload)
	}
	return reqID, payload, nil
}

func (s *Store) SaveSDActionResult(res ActionResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE worker_state SET sd_action_res_json = ? WHERE id = 1`, string(raw))
	return err
}

// --- Web Push Subscriptions, VAPID Keys & Notification Outbox ---

func (s *Store) GetVAPIDKeys() (VAPIDKeys, bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'vapid_keys'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return VAPIDKeys{}, false, nil
	}
	if err != nil {
		return VAPIDKeys{}, false, err
	}
	var keys VAPIDKeys
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return VAPIDKeys{}, false, err
	}
	return keys, true, nil
}

func (s *Store) SaveVAPIDKeys(keys VAPIDKeys) error {
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		INSERT INTO settings (key, value) VALUES ('vapid_keys', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, string(raw))
	return err
}

func (s *Store) UpsertPushSubscription(sub PushSubscription) error {
	if strings.TrimSpace(sub.Endpoint) == "" || strings.TrimSpace(sub.P256DH) == "" || strings.TrimSpace(sub.Auth) == "" {
		return errors.New("endpoint, p256dh, and auth are required")
	}
	_, err := s.db.Exec(`
		INSERT INTO push_subscriptions (endpoint, p256dh, auth, user_agent, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(endpoint) DO UPDATE SET
			p256dh = excluded.p256dh,
			auth = excluded.auth,
			user_agent = excluded.user_agent
	`, sub.Endpoint, sub.P256DH, sub.Auth, sub.UserAgent, nowISO())
	return err
}

func (s *Store) DeletePushSubscription(endpoint string) error {
	_, err := s.db.Exec(`DELETE FROM push_subscriptions WHERE endpoint = ?`, endpoint)
	return err
}

func (s *Store) ListPushSubscriptions() ([]PushSubscription, error) {
	rows, err := s.db.Query(`
		SELECT id, endpoint, p256dh, auth, user_agent, created_at
		FROM push_subscriptions ORDER BY id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PushSubscription, 0)
	for rows.Next() {
		var sub PushSubscription
		if err := rows.Scan(&sub.ID, &sub.Endpoint, &sub.P256DH, &sub.Auth, &sub.UserAgent, &sub.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func (s *Store) CountPushSubscriptions() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM push_subscriptions`).Scan(&n)
	return n, err
}

func (s *Store) EnqueueNotification(eventType, title, body, tag, url string) error {
	if url == "" {
		url = "/"
	}
	_, err := s.db.Exec(`
		INSERT INTO notification_events (event_type, title, body, tag, url, sent, created_at)
		VALUES (?, ?, ?, ?, ?, 0, ?)
	`, eventType, title, body, tag, url, nowISO())
	return err
}

func (s *Store) ListUnsentNotifications(limit int) ([]NotificationEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT id, event_type, title, body, tag, url, sent, created_at
		FROM notification_events WHERE sent = 0 ORDER BY id ASC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]NotificationEvent, 0)
	for rows.Next() {
		var ev NotificationEvent
		var sent int
		if err := rows.Scan(&ev.ID, &ev.EventType, &ev.Title, &ev.Body, &ev.Tag, &ev.URL, &sent, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Sent = sent != 0
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) MarkNotificationSent(id int64) error {
	_, err := s.db.Exec(`UPDATE notification_events SET sent = 1 WHERE id = ?`, id)
	return err
}

// --- Storage Snapshots & Wii U Installed Title Inventory ---

func safeUsedBytes(total, free uint64) uint64 {
	if total > free {
		return total - free
	}
	return 0
}

func (s *Store) SaveWiiUStorageReport(rep StorageReportInput, srvDisk ServerDiskUsage) (StorageSnapshot, bool, error) {
	now := nowISO()
	trigger := strings.TrimSpace(rep.Trigger)
	if trigger == "" {
		trigger = "scan"
	}
	usbUsed := safeUsedBytes(rep.USBTotalBytes, rep.USBFreeBytes)
	sdUsed := safeUsedBytes(rep.SDTotalBytes, rep.SDFreeBytes)

	tx, err := s.db.Begin()
	if err != nil {
		return StorageSnapshot{}, false, err
	}
	defer tx.Rollback()

	installedSet := make(map[string]struct{}, len(rep.Titles))
	if rep.USBTotalBytes > 0 {
		if _, err := tx.Exec(`DELETE FROM wiiu_installed_titles`); err != nil {
			return StorageSnapshot{}, false, err
		}
		for _, t := range rep.Titles {
			tid := strings.ToUpper(strings.TrimSpace(t.TitleID))
			if tid == "" || t.Path == "" {
				continue
			}
			installedSet[tid] = struct{}{}
			dev := t.Device
			if dev == "" {
				dev = "usb"
			}
			if _, err := tx.Exec(`
				INSERT OR REPLACE INTO wiiu_installed_titles
					(title_id, path, app_type, version, size_bytes, device, scanned_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)
			`, tid, t.Path, int64(t.AppType), int64(t.Version), int64(t.SizeBytes), dev, now); err != nil {
				return StorageSnapshot{}, false, err
			}
		}

		// Reconcile ftp_jobs against actual USB drive contents after uninstalls.
		if trigger == "uninstall" {
			rows, err := tx.Query(`SELECT id, UPPER(title_id) FROM ftp_jobs WHERE install_status = ?`, InstallStatusInstalled)
			if err == nil {
				var resetIDs []int64
				for rows.Next() {
					var fid int64
					var ftid string
					if rows.Scan(&fid, &ftid) == nil {
						if _, stillThere := installedSet[ftid]; !stillThere {
							resetIDs = append(resetIDs, fid)
						}
					}
				}
				_ = rows.Close()
				for _, fid := range resetIDs {
					_, _ = tx.Exec(`UPDATE ftp_jobs SET install_status = ?, updated_at = ? WHERE id = ?`, InstallStatusNone, now, fid)
				}
			}
		}
	}

	// Update live worker_state storage columns (preserve non-zero prior values if a drive wasn't attached).
	_, err = tx.Exec(`
		UPDATE worker_state
		SET usb_total_bytes = CASE WHEN ? > 0 THEN ? ELSE usb_total_bytes END,
		    usb_free_bytes = CASE WHEN ? > 0 THEN ? ELSE usb_free_bytes END,
		    sd_total_bytes = CASE WHEN ? > 0 THEN ? ELSE sd_total_bytes END,
		    sd_free_bytes = CASE WHEN ? > 0 THEN ? ELSE sd_free_bytes END,
		    storage_scanned_at = ?
		WHERE id = 1
	`,
		int64(rep.USBTotalBytes), int64(rep.USBTotalBytes),
		int64(rep.USBTotalBytes), int64(rep.USBFreeBytes),
		int64(rep.SDTotalBytes), int64(rep.SDTotalBytes),
		int64(rep.SDTotalBytes), int64(rep.SDFreeBytes),
		now,
	)
	if err != nil {
		return StorageSnapshot{}, false, err
	}

	res, err := tx.Exec(`
		INSERT INTO storage_snapshots (
			recorded_at, trigger, trigger_label,
			usb_total_bytes, usb_free_bytes, usb_used_bytes,
			sd_total_bytes, sd_free_bytes, sd_used_bytes,
			usb_title_count, tower_wup_bytes, tower_decrypted_bytes, tower_files_bytes, tower_free_bytes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		now, trigger, strings.TrimSpace(rep.TriggerLabel),
		int64(rep.USBTotalBytes), int64(rep.USBFreeBytes), int64(usbUsed),
		int64(rep.SDTotalBytes), int64(rep.SDFreeBytes), int64(sdUsed),
		len(installedSet), int64(srvDisk.WUPBytes), int64(srvDisk.DecryptedBytes), int64(srvDisk.FilesBytes), int64(srvDisk.DiskFreeBytes),
	)
	if err != nil {
		return StorageSnapshot{}, false, err
	}
	snapID, _ := res.LastInsertId()

	if err := tx.Commit(); err != nil {
		return StorageSnapshot{}, false, err
	}

	snap := StorageSnapshot{
		ID:                   snapID,
		RecordedAt:           now,
		Trigger:              trigger,
		TriggerLabel:         strings.TrimSpace(rep.TriggerLabel),
		USBTotalBytes:        rep.USBTotalBytes,
		USBFreeBytes:         rep.USBFreeBytes,
		USBUsedBytes:         usbUsed,
		SDTotalBytes:         rep.SDTotalBytes,
		SDFreeBytes:          rep.SDFreeBytes,
		SDUsedBytes:          sdUsed,
		USBTitleCount:        len(installedSet),
		ServerWUPBytes:       srvDisk.WUPBytes,
		ServerDecryptedBytes: srvDisk.DecryptedBytes,
		ServerFilesBytes:     srvDisk.FilesBytes,
		ServerFreeBytes:      srvDisk.DiskFreeBytes,
	}

	// Low USB free space alert with 2 GB hysteresis so it never spams.
	lowAlerted := false
	cfg, cfgErr := s.GetSettings()
	if cfgErr == nil && cfg.LowUSBAlertGB > 0 && rep.USBTotalBytes > 0 {
		var alertSent int
		_ = s.db.QueryRow(`SELECT low_usb_alert_sent FROM worker_state WHERE id = 1`).Scan(&alertSent)
		thresh := uint64(cfg.LowUSBAlertGB) * (1 << 30)
		hysteresis := uint64(2) * (1 << 30)
		if rep.USBFreeBytes < thresh && alertSent == 0 {
			_, _ = s.db.Exec(`UPDATE worker_state SET low_usb_alert_sent = 1 WHERE id = 1`)
			freeGB := float64(rep.USBFreeBytes) / float64(1<<30)
			_ = s.EnqueueNotification(
				"low_space",
				"Wii U USB Storage Low",
				fmt.Sprintf("Only %.1f GB free on your Wii U USB drive (below %d GB alert threshold). Open Storage to manage games.", freeGB, cfg.LowUSBAlertGB),
				"wiiu-low-usb-space",
				"/#storage",
			)
			lowAlerted = true
		} else if rep.USBFreeBytes >= thresh+hysteresis && alertSent != 0 {
			_, _ = s.db.Exec(`UPDATE worker_state SET low_usb_alert_sent = 0 WHERE id = 1`)
		}
	}

	return snap, lowAlerted, nil
}

func (s *Store) RecordServerStorageSnapshot(triggerLabel string, srvDisk ServerDiskUsage) (StorageSnapshot, error) {
	now := nowISO()
	ws, _ := s.GetWorkerState()
	titles, _ := s.ListWiiUInstalledTitles()
	usbUsed := safeUsedBytes(ws.USBTotalBytes, ws.USBFreeBytes)
	sdUsed := safeUsedBytes(ws.SDTotalBytes, ws.SDFreeBytes)

	res, err := s.db.Exec(`
		INSERT INTO storage_snapshots (
			recorded_at, trigger, trigger_label,
			usb_total_bytes, usb_free_bytes, usb_used_bytes,
			sd_total_bytes, sd_free_bytes, sd_used_bytes,
			usb_title_count, tower_wup_bytes, tower_decrypted_bytes, tower_files_bytes, tower_free_bytes
		) VALUES (?, 'server', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		now, strings.TrimSpace(triggerLabel),
		int64(ws.USBTotalBytes), int64(ws.USBFreeBytes), int64(usbUsed),
		int64(ws.SDTotalBytes), int64(ws.SDFreeBytes), int64(sdUsed),
		len(titles), int64(srvDisk.WUPBytes), int64(srvDisk.DecryptedBytes), int64(srvDisk.FilesBytes), int64(srvDisk.DiskFreeBytes),
	)
	if err != nil {
		return StorageSnapshot{}, err
	}
	id, _ := res.LastInsertId()
	return StorageSnapshot{
		ID:                   id,
		RecordedAt:           now,
		Trigger:              "server",
		TriggerLabel:         strings.TrimSpace(triggerLabel),
		USBTotalBytes:        ws.USBTotalBytes,
		USBFreeBytes:         ws.USBFreeBytes,
		USBUsedBytes:         usbUsed,
		SDTotalBytes:         ws.SDTotalBytes,
		SDFreeBytes:          ws.SDFreeBytes,
		SDUsedBytes:          sdUsed,
		USBTitleCount:        len(titles),
		ServerWUPBytes:       srvDisk.WUPBytes,
		ServerDecryptedBytes: srvDisk.DecryptedBytes,
		ServerFilesBytes:     srvDisk.FilesBytes,
		ServerFreeBytes:      srvDisk.DiskFreeBytes,
	}, nil
}

func (s *Store) ListStorageSnapshots(days int) ([]StorageSnapshot, error) {
	var rows *sql.Rows
	var err error
	if days > 0 {
		cutoff := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour).Format(time.RFC3339)
		rows, err = s.db.Query(`
			SELECT id, recorded_at, trigger, trigger_label,
			       usb_total_bytes, usb_free_bytes, usb_used_bytes,
			       sd_total_bytes, sd_free_bytes, sd_used_bytes,
			       usb_title_count, tower_wup_bytes, tower_decrypted_bytes, tower_files_bytes, tower_free_bytes
			FROM storage_snapshots
			WHERE recorded_at >= ?
			ORDER BY id ASC
		`, cutoff)
	} else {
		rows, err = s.db.Query(`
			SELECT id, recorded_at, trigger, trigger_label,
			       usb_total_bytes, usb_free_bytes, usb_used_bytes,
			       sd_total_bytes, sd_free_bytes, sd_used_bytes,
			       usb_title_count, tower_wup_bytes, tower_decrypted_bytes, tower_files_bytes, tower_free_bytes
			FROM storage_snapshots
			ORDER BY id ASC
		`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]StorageSnapshot, 0)
	for rows.Next() {
		var sp StorageSnapshot
		var ut, uf, uu, st, sf, su, tw, td, tf, tfree int64
		if err := rows.Scan(
			&sp.ID, &sp.RecordedAt, &sp.Trigger, &sp.TriggerLabel,
			&ut, &uf, &uu, &st, &sf, &su,
			&sp.USBTitleCount, &tw, &td, &tf, &tfree,
		); err != nil {
			return nil, err
		}
		if ut > 0 { sp.USBTotalBytes = uint64(ut) }
		if uf > 0 { sp.USBFreeBytes = uint64(uf) }
		if uu > 0 { sp.USBUsedBytes = uint64(uu) }
		if st > 0 { sp.SDTotalBytes = uint64(st) }
		if sf > 0 { sp.SDFreeBytes = uint64(sf) }
		if su > 0 { sp.SDUsedBytes = uint64(su) }
		if tw > 0 { sp.ServerWUPBytes = uint64(tw) }
		if td > 0 { sp.ServerDecryptedBytes = uint64(td) }
		if tf > 0 { sp.ServerFilesBytes = uint64(tf) }
		if tfree > 0 { sp.ServerFreeBytes = uint64(tfree) }
		out = append(out, sp)
	}
	return out, rows.Err()
}

func (s *Store) ListWiiUInstalledTitles() ([]WiiUInstalledTitle, error) {
	rows, err := s.db.Query(`
		SELECT title_id, path, app_type, version, size_bytes, device, scanned_at
		FROM wiiu_installed_titles
		ORDER BY size_bytes DESC, title_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WiiUInstalledTitle, 0)
	for rows.Next() {
		var t WiiUInstalledTitle
		var appType, ver, sz int64
		if err := rows.Scan(&t.TitleID, &t.Path, &appType, &ver, &sz, &t.Device, &t.ScannedAt); err != nil {
			return nil, err
		}
		if appType > 0 { t.AppType = uint32(appType) }
		if ver > 0 { t.Version = uint16(ver) }
		if sz > 0 { t.SizeBytes = uint64(sz) }
		out = append(out, t)
	}
	return out, rows.Err()
}
