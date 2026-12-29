package move

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// Progress is what one precopy or cutover run has sent so far, reported to
// the control plane while it runs so the server's page can show it.
type Progress struct {
	Run       string `json:"run"`
	Kind      string `json:"kind"`
	Stage     string `json:"stage"`
	Media     Count  `json:"media"`
	Databases Count  `json:"databases"`
	Finished  bool   `json:"finished"`
	Error     string `json:"error,omitempty"`
}

// Count is the files and bytes of one stage: what this run has to send, and
// what it has sent.
type Count struct {
	FilesDone  int   `json:"files_done"`
	FilesTotal int   `json:"files_total"`
	BytesDone  int64 `json:"bytes_done"`
	BytesTotal int64 `json:"bytes_total"`
}

// tracker counts a run's uploads. Bytes are counted as they are read, so a
// large database file moves the numbers while it uploads.
type tracker struct {
	mu sync.Mutex
	p  Progress
}

func (t *tracker) start(stage string, files int, bytes int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.p.Stage = stage
	*t.count() = Count{FilesTotal: files, BytesTotal: bytes}
}

func (t *tracker) sent(bytes int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.count().BytesDone += bytes
}

func (t *tracker) fileDone() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.count().FilesDone++
}

func (t *tracker) snapshot() Progress {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.p
}

func (t *tracker) count() *Count {
	if t.p.Stage == "databases" {
		return &t.p.Databases
	}
	return &t.p.Media
}

// track reports the run's progress every ProgressEvery until the returned
// function is called with how it ended. A report that fails is skipped:
// the upload matters more than the page.
func (m *Mover) track(ctx context.Context, kind string) (*tracker, func(error)) {
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	t := &tracker{p: Progress{Run: hex.EncodeToString(id), Kind: kind, Stage: "media"}}
	m.Client.OnSent = t.sent

	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		every := m.ProgressEvery
		if every <= 0 {
			every = 2 * time.Second
		}
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = m.Client.Progress(ctx, t.snapshot())
			}
		}
	}()

	var once sync.Once
	return t, func(err error) {
		once.Do(func() {
			close(stop)
			<-stopped
			m.Client.OnSent = nil
			final := t.snapshot()
			final.Finished = true
			switch {
			case errors.Is(err, context.Canceled):
				final.Error = "Stopped before it finished."
			case err != nil:
				final.Error = err.Error()
			}
			// The run's own context may be canceled by now.
			reportCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = m.Client.Progress(reportCtx, final)
		})
	}
}
