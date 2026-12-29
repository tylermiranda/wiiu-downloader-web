package downloader

import (
	"sync"
	"time"
)

// ProgressSnapshot captures a thread-safe point-in-time progress view for a single job.
type ProgressSnapshot struct {
	JobID       int64
	GameTitle   string
	Phase       string // "downloading", "paused", "decrypting"
	BytesDone   int64
	BytesTotal  int64
	SpeedBPS    int64
	CurrentFile string
	DecryptPct  float64
	Cancelled   bool
}

// WebProgressReporter implements wiiudownloader.ProgressReporter and pauseAwareReporter.
type WebProgressReporter struct {
	mu           sync.Mutex
	cond         *sync.Cond
	jobID        int64
	gameTitle    string
	phase        string
	bytesTotal   int64
	fileBytes    map[string]int64
	currentFile  string
	decryptPct   float64
	paused       bool
	cancelled    bool
	doneCh       chan struct{}
	doneOnce     sync.Once
	startTime    time.Time
	lastSampleAt time.Time
	lastSampleB  int64
	emaSpeedBPS  float64
	onUpdate     func(ProgressSnapshot)
	lastFlush    time.Time
}

func NewWebProgressReporter(jobID int64, onUpdate func(ProgressSnapshot)) *WebProgressReporter {
	r := &WebProgressReporter{
		jobID:     jobID,
		phase:     "downloading",
		fileBytes: make(map[string]int64),
		doneCh:    make(chan struct{}),
		onUpdate:  onUpdate,
	}
	r.cond = sync.NewCond(&r.mu)
	return r
}

func (r *WebProgressReporter) SetGameTitle(title string) {
	r.mu.Lock()
	r.gameTitle = title
	r.mu.Unlock()
}

func (r *WebProgressReporter) ResetTotals() {
	r.mu.Lock()
	r.fileBytes = make(map[string]int64)
	r.bytesTotal = 0
	r.currentFile = ""
	r.decryptPct = 0
	r.emaSpeedBPS = 0
	r.lastSampleB = 0
	r.lastSampleAt = time.Now()
	r.phase = "downloading"
	r.mu.Unlock()
}

func (r *WebProgressReporter) SetDownloadSize(size int64) {
	r.mu.Lock()
	r.bytesTotal = size
	snap := r.snapshotLocked()
	r.mu.Unlock()
	r.emit(snap, true)
}

func (r *WebProgressReporter) SetStartTime(startTime time.Time) {
	r.mu.Lock()
	r.startTime = startTime
	r.lastSampleAt = startTime
	r.lastSampleB = r.sumBytesLocked()
	r.mu.Unlock()
}

func (r *WebProgressReporter) UpdateDownloadProgress(downloaded int64, filename string) {
	r.mu.Lock()
	r.fileBytes[filename] += downloaded
	r.currentFile = filename
	if r.phase != "paused" {
		r.phase = "downloading"
	}
	r.updateSpeedLocked()
	snap := r.snapshotLocked()
	shouldFlush := time.Since(r.lastFlush) >= 350*time.Millisecond
	if shouldFlush {
		r.lastFlush = time.Now()
	}
	r.mu.Unlock()
	if shouldFlush {
		r.emit(snap, false)
	}
}

func (r *WebProgressReporter) SetTotalDownloadedForFile(filename string, downloaded int64) {
	r.mu.Lock()
	r.fileBytes[filename] = downloaded
	r.currentFile = filename
	r.lastSampleB = r.sumBytesLocked()
	r.lastSampleAt = time.Now()
	snap := r.snapshotLocked()
	r.mu.Unlock()
	r.emit(snap, false)
}

func (r *WebProgressReporter) MarkFileAsDone(filename string) {
	r.mu.Lock()
	r.currentFile = filename
	snap := r.snapshotLocked()
	r.lastFlush = time.Now()
	r.mu.Unlock()
	r.emit(snap, true)
}

func (r *WebProgressReporter) UpdateDecryptionProgress(progress float64) {
	r.mu.Lock()
	pct := progress * 100.0
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	r.phase = "decrypting"
	r.decryptPct = pct
	r.emaSpeedBPS = 0
	snap := r.snapshotLocked()
	shouldFlush := pct >= 100 || time.Since(r.lastFlush) >= 350*time.Millisecond
	if shouldFlush {
		r.lastFlush = time.Now()
	}
	r.mu.Unlock()
	if shouldFlush {
		r.emit(snap, pct >= 100)
	}
}

func (r *WebProgressReporter) Cancelled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelled
}

func (r *WebProgressReporter) SetCancelled() {
	r.mu.Lock()
	r.cancelled = true
	r.paused = false
	r.doneOnce.Do(func() { close(r.doneCh) })
	r.cond.Broadcast()
	snap := r.snapshotLocked()
	r.mu.Unlock()
	r.emit(snap, true)
}

func (r *WebProgressReporter) Done() <-chan struct{} {
	return r.doneCh
}

func (r *WebProgressReporter) SetPaused(paused bool) {
	r.mu.Lock()
	if r.cancelled {
		r.mu.Unlock()
		return
	}
	r.paused = paused
	if paused {
		r.phase = "paused"
		r.emaSpeedBPS = 0
	} else {
		r.phase = "downloading"
		r.lastSampleAt = time.Now()
		r.lastSampleB = r.sumBytesLocked()
	}
	r.cond.Broadcast()
	snap := r.snapshotLocked()
	r.mu.Unlock()
	r.emit(snap, true)
}

func (r *WebProgressReporter) IsPaused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paused
}

// WaitIfPaused blocks while paused; returns true if execution may proceed, false if cancelled.
func (r *WebProgressReporter) WaitIfPaused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.paused && !r.cancelled {
		r.cond.Wait()
	}
	return !r.cancelled
}

func (r *WebProgressReporter) Snapshot() ProgressSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked()
}

func (r *WebProgressReporter) sumBytesLocked() int64 {
	var total int64
	for _, v := range r.fileBytes {
		total += v
	}
	return total
}

func (r *WebProgressReporter) updateSpeedLocked() {
	now := time.Now()
	elapsed := now.Sub(r.lastSampleAt).Seconds()
	if elapsed < 0.4 {
		return
	}
	cur := r.sumBytesLocked()
	delta := cur - r.lastSampleB
	if delta < 0 {
		delta = 0
	}
	inst := float64(delta) / elapsed
	if r.emaSpeedBPS <= 0 {
		r.emaSpeedBPS = inst
	} else {
		r.emaSpeedBPS = 0.35*inst + 0.65*r.emaSpeedBPS
	}
	r.lastSampleAt = now
	r.lastSampleB = cur
}

func (r *WebProgressReporter) snapshotLocked() ProgressSnapshot {
	done := r.sumBytesLocked()
	if r.bytesTotal > 0 && done > r.bytesTotal {
		done = r.bytesTotal
	}
	return ProgressSnapshot{
		JobID:       r.jobID,
		GameTitle:   r.gameTitle,
		Phase:       r.phase,
		BytesDone:   done,
		BytesTotal:  r.bytesTotal,
		SpeedBPS:    int64(r.emaSpeedBPS),
		CurrentFile: r.currentFile,
		DecryptPct:  r.decryptPct,
		Cancelled:   r.cancelled,
	}
}

func (r *WebProgressReporter) emit(snap ProgressSnapshot, _ bool) {
	if r.onUpdate != nil {
		r.onUpdate(snap)
	}
}
