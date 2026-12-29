// Package move is protobase-move: it copies a Bluesky reference PDS on this
// machine into an import slot on Protobase, while it runs, then stops it and
// hands it over. See the usage in main.go for the commands.
package move

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Mover runs the commands.
type Mover struct {
	Client *Client
	Source *Source
	Out    io.Writer
	In     io.Reader

	// Workers is how many blobs upload at once.
	Workers int

	// Poll is how often the import's progress is read.
	Poll time.Duration

	// ProgressEvery is how often a precopy or cutover reports its uploads.
	ProgressEvery time.Duration
}

// New finds the PDS and builds a Mover.
func New(ctx context.Context, client *Client, locate LocateOptions, out io.Writer, in io.Reader) (*Mover, error) {
	if client.HTTP == nil {
		client.HTTP = newHTTP()
	}
	reader, ok := in.(*bufio.Reader)
	if !ok {
		reader = bufio.NewReader(in)
	}
	in = reader
	locate.In, locate.Out = in, out
	source, err := Locate(ctx, locate)
	if err != nil {
		return nil, err
	}
	if source.Bucket != nil && source.Bucket.HTTP == nil {
		source.Bucket.HTTP = client.HTTP
	}
	return &Mover{Client: client, Source: source, Out: out, In: in, Workers: 8, Poll: 5 * time.Second, ProgressEvery: 2 * time.Second}, nil
}

// slot reads the slot and points uploads at its address unless one was given.
func (m *Mover) slot(ctx context.Context) (*Slot, error) {
	slot, err := m.Client.Slot(ctx)
	if err != nil {
		return nil, err
	}
	if m.Client.UploadURL == "" {
		m.Client.UploadURL = slot.UploadURL
	}
	if slot.Hostname != m.Source.Hostname {
		return nil, fmt.Errorf("this slot is for %s, and this server is %s", slot.Hostname, m.Source.Hostname)
	}
	return slot, nil
}

// Connect checks the token and tells Protobase what this server holds. It
// copies nothing.
func (m *Mover) Connect(ctx context.Context) error {
	_, blobs, err := m.check(ctx)
	if err != nil {
		return err
	}
	var bytes int64
	for _, b := range blobs {
		bytes += b.size
	}
	m.say("Connected. %d blobs (%s) to copy.", len(blobs), humanBytes(bytes))
	m.say("Run protobase-move precopy to copy it while it keeps running.")
	return nil
}

// Describe says where the PDS and its data were found.
func (m *Mover) Describe() {
	s := m.Source
	for _, line := range s.Found {
		m.say("%s", line)
	}
	m.say("Hostname: %s, port %d", s.Hostname, s.Port)
	m.say("Account database: %s", hostOrSame(s, s.AccountDB))
	m.say("Actor stores: %s", hostOrSame(s, s.ActorsDir))
	if s.Bucket != nil {
		m.say("Blobs: S3 bucket %s", s.Env["PDS_BLOBSTORE_S3_BUCKET"])
	} else {
		m.say("Blobs: %s", s.BlobDirHost)
	}
}

func hostOrSame(s *Source, p string) string {
	if host, ok := s.Host(p); ok {
		return host
	}
	return p
}

// Check finds the PDS, asks it for its status, lists its blobs and copies
// its databases here, checking each copy. It sends nothing to Protobase.
func (m *Mover) Check(ctx context.Context) error {
	if running, err := m.Source.Runtime.Running(ctx); err == nil && !running {
		m.say("The PDS is stopped, so its repos were not counted")
	} else {
		status, err := m.Source.Runtime.Status(ctx, m.Source)
		if err != nil {
			return err
		}
		m.say("%s runs %s with %d repos", m.Source.Hostname, status.Version, status.Repos)
	}
	blobs, err := m.listBlobs(ctx)
	if err != nil {
		return err
	}
	var size int64
	for _, b := range blobs {
		size += b.size
	}
	m.say("Blobs: %d (%s) in the %s blob store", len(blobs), humanBytes(size), m.blobstore())
	snapshots, err := m.Source.Snapshots(ctx)
	if err != nil {
		return err
	}
	m.say("Databases: %d files copied and checked in %s (%s)", len(snapshots), m.Source.snapshotDirHost(), humanBytes(m.Source.dataBytes()))
	m.say("Everything protobase-move needs was found. Nothing was sent.")
	return nil
}

// Precopy uploads the blobs and databases while the PDS runs. Run it as
// often as needed: each run sends only what changed.
func (m *Mover) Precopy(ctx context.Context) (err error) {
	_, blobs, err := m.check(ctx)
	if err != nil {
		return err
	}

	tr, finish := m.track(ctx, "precopy")
	defer func() { finish(err) }()

	// The databases go first: the edge takes blobs only for accounts whose
	// actor store is staged.
	if err := m.uploadDatabases(ctx, tr); err != nil {
		return err
	}
	return m.uploadBlobs(ctx, blobs, tr)
}

// check reads the slot and the server, and reports the server to Protobase,
// which marks the slot connected the first time.
func (m *Mover) check(ctx context.Context) (Status, []blob, error) {
	slot, err := m.slot(ctx)
	if err != nil {
		return Status{}, nil, err
	}
	if slot.Phase == "importing" || slot.Phase == "done" {
		return Status{}, nil, fmt.Errorf("the slot is %s, so there is nothing left to copy", slot.Phase)
	}

	status, err := m.Source.Runtime.Status(ctx, m.Source)
	if err != nil {
		return Status{}, nil, err
	}
	m.say("%s runs %s with %d repos", m.Source.Hostname, status.Version, status.Repos)

	blobs, err := m.listBlobs(ctx)
	if err != nil {
		return Status{}, nil, err
	}
	if _, err := m.Client.Report(ctx, m.report(status, blobs)); err != nil {
		return Status{}, nil, err
	}
	return status, blobs, nil
}

// Cutover stops the PDS, uploads what changed since the last pre-copy and
// hands the server over. Anything failing before the import starts, or the
// import failing, starts the PDS here again.
func (m *Mover) Cutover(ctx context.Context, confirmed bool) (err error) {
	slot, err := m.slot(ctx)
	if err != nil {
		return err
	}
	if slot.Phase != "copying" && slot.Phase != "failed" {
		return fmt.Errorf("the slot is %s. Run precopy first", slot.Phase)
	}
	if p := slot.HostnameProof; p != nil {
		m.say("Add this DNS record first. It proves %s is yours and changes nothing else:", m.Source.Hostname)
		m.say("  %s  %s  %s", p.Type, p.Name, p.Value)
		return errors.New("the hostname is not proven yet. Nothing changed. Run cutover again once the record is in place")
	}

	status, err := m.Source.Runtime.Status(ctx, m.Source)
	if err != nil {
		return err
	}

	m.say("This stops %s here (%d repos) and starts it on Protobase.", m.Source.Hostname, status.Repos)
	m.say("It stays down until the import finishes, and requests reach Protobase only once %s routes there.", m.Source.Hostname)
	if !confirmed && !m.confirm("Type yes to continue: ") {
		return errors.New("stopped. Nothing changed")
	}

	if err := m.Source.Runtime.Stop(ctx); err != nil {
		return fmt.Errorf("the PDS could not be stopped: %w", err)
	}
	if running, err := m.Source.Runtime.Running(ctx); err == nil && running {
		m.startAgain(errors.New("the PDS still runs after being stopped"))
		return errors.New("the PDS still runs after being stopped, so nothing was handed over")
	}
	m.say("Stopped %s", m.Source.Runtime.Describe())

	handedOver, importUnknown := false, false
	defer func() {
		switch {
		case err == nil || handedOver:
		case importUnknown:
			m.say("The import's outcome is not known: %v", err)
			m.say("%s stays stopped here. Run protobase-move status. If it failed, protobase-move rollback starts it here again.", m.Source.Runtime.Describe())
		default:
			m.startAgain(err)
		}
	}()

	if err := m.sendRest(ctx); err != nil {
		return err
	}

	sealed, err := Seal(slot.SealKey, []byte(sealable(m.Source.Env)))
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, p := range slot.Progress {
		seen[p.At+p.Message] = true
	}
	if _, err := m.Client.Import(ctx, sealed, status.Repos); err != nil {
		return err
	}
	m.say("Import started")

	final, err := m.follow(ctx, seen)
	if err != nil {
		importUnknown = true
		return err
	}
	if final.Phase != "done" {
		return fmt.Errorf("the import failed: %s", final.Error)
	}
	handedOver = true

	m.say("")
	m.say("%s runs on Protobase.", m.Source.Hostname)
	if len(final.Records) > 0 {
		m.say("Add these records if they are not there already. Until the CNAME records point at Protobase, requests still reach this machine, where the PDS is stopped.")
		for _, record := range final.Records {
			m.say("  %s  %s  %s", record.Type, record.Name, record.Value)
		}
	}
	m.say("The PDS here stays stopped with its data. protobase-move rollback starts it again and stops the copy on Protobase, within the first hour. Anything written on Protobase since is not carried back.")
	return nil
}

// Rollback stops the server on Protobase and starts the PDS here again.
func (m *Mover) Rollback(ctx context.Context) error {
	if _, err := m.Client.Rollback(ctx); err != nil {
		return err
	}
	m.say("The copy on Protobase is stopped")
	if err := m.Source.Runtime.Start(ctx); err != nil {
		return fmt.Errorf("the PDS here could not be started. Start %s by hand: %w", m.Source.Runtime.Describe(), err)
	}
	m.say("Started %s", m.Source.Runtime.Describe())
	return nil
}

// Status prints the slot and its latest progress.
func (m *Mover) Status(ctx context.Context) error {
	slot, err := m.slot(ctx)
	if err != nil {
		return err
	}
	m.say("Slot %s for %s: %s", slot.Slot, slot.Hostname, slot.Phase)
	if slot.Error != "" {
		m.say("Last error: %s", slot.Error)
	}
	for _, p := range slot.Progress {
		m.say("  %s  %s", p.At, p.Message)
	}
	return nil
}

// sendRest uploads what changed since the last pre-copy, once the PDS is
// stopped, and reports it as the cutover's run.
func (m *Mover) sendRest(ctx context.Context) (err error) {
	tr, finish := m.track(ctx, "cutover")
	defer func() { finish(err) }()

	blobs, err := m.listBlobs(ctx)
	if err != nil {
		return err
	}
	if err := m.uploadDatabases(ctx, tr); err != nil {
		return err
	}
	return m.uploadBlobs(ctx, blobs, tr)
}

func (m *Mover) startAgain(cause error) {
	m.say("Starting %s here again, since the move did not finish: %v", m.Source.Runtime.Describe(), cause)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := m.Source.Runtime.Start(ctx); err != nil {
		m.say("It could not be started. Start %s by hand: %v", m.Source.Runtime.Describe(), err)
	}
}

// follow prints the import's progress until it finishes or fails. Lines
// already shown before the import are in seen.
func (m *Mover) follow(ctx context.Context, seen map[string]bool) (*Slot, error) {
	for {
		slot, err := m.Client.Slot(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range slot.Progress {
			if key := p.At + p.Message; !seen[key] {
				seen[key] = true
				m.say("  %s", p.Message)
			}
		}
		if slot.Phase == "done" || slot.Phase == "failed" {
			return slot, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(m.Poll):
		}
	}
}

func (m *Mover) report(status Status, blobs []blob) Report {
	r := Report{Hostname: m.Source.Hostname, Version: status.Version, Accounts: status.Repos, BlobCount: len(blobs), Blobstore: m.blobstore()}
	for _, b := range blobs {
		r.BlobBytes += b.size
	}
	r.DataBytes = m.Source.dataBytes()
	return r
}

func (m *Mover) blobstore() string {
	if m.Source.Bucket != nil {
		return "s3"
	}
	return "disk"
}

// blob is one blob in the store: a file on disk, or a key in the bucket.
type blob struct {
	did, cid  string
	path, key string
	size      int64
}

var (
	didDir  = regexp.MustCompile(`^did:[a-z]+:[a-zA-Z0-9._:%-]+$`)
	cidFile = regexp.MustCompile(`^b[a-z2-7]{20,}$`)
)

// listBlobs finds every stored blob, laid out as <did>/<cid> on disk and
// as blocks/<did>/<cid> in a bucket.
func (m *Mover) listBlobs(ctx context.Context) ([]blob, error) {
	if m.Source.Bucket != nil {
		return m.listBucketBlobs(ctx)
	}
	dids, err := os.ReadDir(m.Source.BlobDirHost)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var blobs []blob
	for _, d := range dids {
		if !d.IsDir() || !didDir.MatchString(d.Name()) {
			continue
		}
		dir := filepath.Join(m.Source.BlobDirHost, d.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if f.IsDir() || !cidFile.MatchString(f.Name()) {
				continue
			}
			info, err := f.Info()
			if err != nil {
				return nil, err
			}
			blobs = append(blobs, blob{did: d.Name(), cid: f.Name(), path: filepath.Join(dir, f.Name()), size: info.Size()})
		}
	}
	return blobs, nil
}

// listBucketBlobs lists blocks/ in the bucket. Uploads in progress (tmp/)
// and blobs taken down (quarantine/) are not stored blobs, as on disk.
func (m *Mover) listBucketBlobs(ctx context.Context) ([]blob, error) {
	objects, err := m.Source.Bucket.List(ctx, "blocks/")
	if err != nil {
		return nil, err
	}
	blobs := make([]blob, 0, len(objects))
	for _, o := range objects {
		parts := strings.Split(strings.TrimPrefix(o.Key, "blocks/"), "/")
		if len(parts) != 2 || !didDir.MatchString(parts[0]) || !cidFile.MatchString(parts[1]) {
			continue
		}
		blobs = append(blobs, blob{did: parts[0], cid: parts[1], key: o.Key, size: o.Size})
	}
	return blobs, nil
}

// bufferLimit is the largest bucket blob held in memory, so a failed upload
// is retried without reading it from the bucket again. Every read is a
// request the bucket's owner pays for, and on most providers so is the data.
const bufferLimit = 16 << 20

// sendBlob uploads one blob from wherever the store keeps it, retrying a
// failed upload.
func (m *Mover) sendBlob(ctx context.Context, b blob) error {
	if b.key == "" {
		return retry(ctx, 3, func() error { return m.Client.PutBlob(ctx, b.did, b.cid, b.path) })
	}
	if b.size <= bufferLimit {
		var data []byte
		err := retry(ctx, 3, func() error {
			body, _, err := m.Source.Bucket.Get(ctx, b.key)
			if err != nil {
				return err
			}
			defer body.Close()
			data, err = io.ReadAll(io.LimitReader(body, bufferLimit+1))
			return err
		})
		if err != nil {
			return err
		}
		return retry(ctx, 3, func() error {
			return m.Client.PutBlobFrom(ctx, b.did, b.cid, bytes.NewReader(data), int64(len(data)))
		})
	}
	return retry(ctx, 3, func() error {
		body, size, err := m.Source.Bucket.Get(ctx, b.key)
		if err != nil {
			return err
		}
		defer body.Close()
		if size < 0 {
			size = b.size
		}
		return m.Client.PutBlobFrom(ctx, b.did, b.cid, body, size)
	})
}

// uploadBlobs sends every blob not sent by an earlier run, several at once.
// What was sent is kept in the work directory, so a run cut off picks up
// where it stopped.
func (m *Mover) uploadBlobs(ctx context.Context, blobs []blob, tr *tracker) error {
	state, err := m.loadState()
	if err != nil {
		return err
	}
	var pending []blob
	var pendingBytes int64
	for _, b := range blobs {
		if !state.Blobs[b.did+"/"+b.cid] {
			pending = append(pending, b)
			pendingBytes += b.size
		}
	}
	tr.start("media", len(pending), pendingBytes)
	m.say("Blobs: %d found, %d to upload", len(blobs), len(pending))
	if len(pending) == 0 {
		return nil
	}

	var (
		mu     sync.Mutex
		done   atomic.Int64
		failed error
		wg     sync.WaitGroup
		queue  = make(chan blob)
	)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers := max(1, m.Workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range queue {
				err := m.sendBlob(ctx, b)
				mu.Lock()
				if err != nil && failed == nil {
					failed = fmt.Errorf("blob %s/%s: %w", b.did, b.cid, err)
					cancel()
				}
				if err == nil {
					state.Blobs[b.did+"/"+b.cid] = true
					tr.fileDone()
				}
				count := done.Add(1)
				if count%500 == 0 {
					m.say("  %d of %d blobs", count, len(pending))
					_ = m.saveState(state)
				}
				mu.Unlock()
			}
		}()
	}
	for _, b := range pending {
		select {
		case queue <- b:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(queue)
	wg.Wait()

	if err := m.saveState(state); err != nil {
		return err
	}
	if failed != nil {
		return failed
	}
	m.say("Blobs: %d uploaded", len(pending))
	return nil
}

// uploadDatabases copies every database, uploads the copies the edge does
// not already hold, and removes staged files the server no longer has.
func (m *Mover) uploadDatabases(ctx context.Context, tr *tracker) error {
	snapshots, err := m.Source.Snapshots(ctx)
	if err != nil {
		return err
	}
	staged, err := m.Client.StagedFiles(ctx)
	if err != nil {
		return err
	}
	held := map[string]string{}
	for _, f := range staged {
		held[f.Path] = f.SHA256
	}

	type upload struct{ rel, path, sum string }
	var (
		local        = map[string]bool{}
		changed      []upload
		changedBytes int64
		root         = m.Source.snapshotDirHost()
	)
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].Path < snapshots[j].Path })
	for _, snap := range snapshots {
		local[snap.Path] = true
		path := filepath.Join(root, filepath.FromSlash(snap.Path))
		sum, err := fileSHA256(path)
		if err != nil {
			return err
		}
		if held[snap.Path] == sum {
			continue
		}
		if info, err := os.Stat(path); err == nil {
			changedBytes += info.Size()
		}
		changed = append(changed, upload{snap.Path, path, sum})
	}

	tr.start("databases", len(changed), changedBytes)
	for _, u := range changed {
		if err := retry(ctx, 3, func() error { return m.Client.PutFile(ctx, u.rel, u.path, u.sum) }); err != nil {
			return fmt.Errorf("%s: %w", u.rel, err)
		}
		tr.fileDone()
	}
	sent := len(changed)
	removed := 0
	for path := range held {
		if !local[path] {
			if err := m.Client.DeleteFile(ctx, path); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			removed++
		}
	}
	m.say("Databases: %d files, %d uploaded, %d removed", len(snapshots), sent, removed)
	return nil
}

// state is what earlier runs sent, kept beside the snapshots.
type state struct {
	Blobs map[string]bool `json:"blobs"`
}

func (m *Mover) statePath() string { return filepath.Join(m.Source.WorkDirHost, "state.json") }

func (m *Mover) loadState() (*state, error) {
	s := &state{Blobs: map[string]bool{}}
	raw, err := os.ReadFile(m.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, err
	}
	if s.Blobs == nil {
		s.Blobs = map[string]bool{}
	}
	return s, nil
}

func (m *Mover) saveState(s *state) error {
	if err := os.MkdirAll(m.Source.WorkDirHost, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := m.statePath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath())
}

func (m *Mover) confirm(prompt string) bool {
	fmt.Fprint(m.Out, prompt)
	line, _ := readLine(m.In)
	return strings.TrimSpace(line) == "yes"
}

func (m *Mover) say(format string, args ...any) {
	fmt.Fprintf(m.Out, format+"\n", args...)
}

func humanBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTP"[exp])
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// retryDelay is the wait before a second attempt, doubled before a third.
var retryDelay = 2 * time.Second

func retry(ctx context.Context, attempts int, call func() error) error {
	var err error
	for attempt := range attempts {
		if err = call(); err == nil || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * retryDelay):
		}
	}
	return err
}
