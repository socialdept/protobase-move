package move

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// Runtime runs the PDS: a Docker container, or a process on this machine.
type Runtime interface {
	Describe() string
	Running(ctx context.Context) (bool, error)
	Stop(ctx context.Context) error
	Start(ctx context.Context) error
	Status(ctx context.Context, s *Source) (Status, error)
	// Snapshot copies the files in jobsFile into target, both paths as the
	// PDS sees them, and returns each copy's integrity check.
	Snapshot(ctx context.Context, s *Source, jobsFile, target string) ([]Snapshot, error)
}

// Source is the PDS being moved, as found on this machine.
type Source struct {
	Runtime Runtime

	// Found says where the PDS and its configuration were found.
	Found []string

	// Env is the configuration the PDS runs with.
	Env      map[string]string
	Hostname string
	Port     int

	// The databases, as the PDS sees them.
	AccountDB, SequencerDB, DidCacheDB, ActorsDir string

	// WorkDir holds the snapshots and the tool's state, beside the account
	// database so the PDS's own driver can write there.
	WorkDir, WorkDirHost string

	// BlobDirHost is the disk blob store on this machine, empty when blobs
	// are on S3.
	BlobDirHost string

	// Bucket reads the blob store when it is an S3 bucket, nil on disk.
	Bucket *S3

	// hostPath maps a path as the PDS sees it to this machine.
	hostPath func(string) (string, bool)
}

// newSource reads the PDS's layout from its configuration the way the PDS
// does: every database under PDS_DATA_DIRECTORY unless its own location is
// set, and relative paths from the PDS's working directory.
func newSource(env map[string]string, hostPath func(string) (string, bool), workingDir string) (*Source, error) {
	s := &Source{Env: env, hostPath: hostPath, Port: 3000}

	s.Hostname = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(env["PDS_HOSTNAME"]), "."))
	if s.Hostname == "" {
		return nil, errors.New("the PDS's configuration has no PDS_HOSTNAME")
	}
	if port, err := strconv.Atoi(env["PDS_PORT"]); err == nil && port > 0 {
		s.Port = port
	}

	abs := func(p string) string {
		if path.IsAbs(p) || workingDir == "" {
			return path.Clean(p)
		}
		return path.Join(workingDir, p)
	}
	loc := func(name string) string {
		if dir := env["PDS_DATA_DIRECTORY"]; dir != "" {
			return abs(path.Join(dir, name))
		}
		return abs(name)
	}
	pick := func(key, name string) string {
		if value := env[key]; value != "" {
			return abs(value)
		}
		return loc(name)
	}
	s.AccountDB = pick("PDS_ACCOUNT_DB_LOCATION", "account.sqlite")
	s.SequencerDB = pick("PDS_SEQUENCER_DB_LOCATION", "sequencer.sqlite")
	s.DidCacheDB = pick("PDS_DID_CACHE_DB_LOCATION", "did_cache.sqlite")
	s.ActorsDir = pick("PDS_ACTOR_STORE_DIRECTORY", "actors")

	account, ok := hostPath(s.AccountDB)
	if !ok {
		return nil, fmt.Errorf("the account database %s is inside the container and not mounted from this machine. protobase-move needs the PDS's data on a volume or bind mount", s.AccountDB)
	}
	if _, err := os.Stat(account); err != nil {
		return nil, fmt.Errorf("the account database was not found at %s: %w", account, err)
	}
	if _, ok := hostPath(s.ActorsDir); !ok {
		return nil, fmt.Errorf("the actor stores %s are inside the container and not mounted from this machine", s.ActorsDir)
	}

	s.WorkDir = path.Join(path.Dir(s.AccountDB), ".protobase-move")
	s.WorkDirHost, _ = hostPath(s.WorkDir)

	disk, bucket := env["PDS_BLOBSTORE_DISK_LOCATION"], env["PDS_BLOBSTORE_S3_BUCKET"]
	switch {
	case disk != "" && bucket != "":
		return nil, errors.New("the PDS's configuration sets both a disk and an S3 blob store")
	case disk != "":
		if s.BlobDirHost, ok = hostPath(abs(disk)); !ok {
			return nil, fmt.Errorf("the blob store %s is inside the container and not mounted from this machine", disk)
		}
	case bucket != "":
		var err error
		if s.Bucket, err = S3FromEnv(env); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("the PDS's configuration sets no blob store")
	}
	return s, nil
}

// Host maps a path as the PDS sees it to this machine.
func (s *Source) Host(p string) (string, bool) { return s.hostPath(p) }

// mountMapper maps container paths to this machine through the longest
// mount that holds them.
func mountMapper(mounts []mount) func(string) (string, bool) {
	return func(inContainer string) (string, bool) {
		inContainer = path.Clean(inContainer)
		best, found := "", false
		bestLen := -1
		for _, m := range mounts {
			dest := path.Clean(m.Destination)
			if inContainer != dest && !strings.HasPrefix(inContainer, dest+"/") {
				continue
			}
			if len(dest) > bestLen {
				best = filepath.Join(m.Source, filepath.FromSlash(strings.TrimPrefix(inContainer, dest)))
				bestLen, found = len(dest), true
			}
		}
		return best, found
	}
}

// sameMachine maps paths unchanged, for a PDS running outside a container.
func sameMachine(p string) (string, bool) { return filepath.FromSlash(p), true }

// job is one file to snapshot: where the PDS keeps it, its path in the
// staged layout Protobase reads, and where it is on this machine.
type job struct {
	From string `json:"from"`
	To   string `json:"to"`
	host string
}

// jobs lists the databases and actor keys to copy.
func (s *Source) jobs() ([]job, error) {
	var jobs []job
	for _, db := range []struct{ at, name string }{{s.AccountDB, "account.sqlite"}, {s.SequencerDB, "sequencer.sqlite"}, {s.DidCacheDB, "did_cache.sqlite"}} {
		host, ok := s.hostPath(db.at)
		if !ok {
			continue
		}
		if _, err := os.Stat(host); err == nil {
			jobs = append(jobs, job{From: db.at, To: db.name, host: host})
		}
	}

	actorsHost, _ := s.hostPath(s.ActorsDir)
	shards, err := os.ReadDir(actorsHost)
	if errors.Is(err, os.ErrNotExist) {
		return jobs, nil
	}
	if err != nil {
		return nil, err
	}
	for _, shard := range shards {
		if !shard.IsDir() {
			continue
		}
		dids, err := os.ReadDir(filepath.Join(actorsHost, shard.Name()))
		if err != nil {
			return nil, err
		}
		for _, did := range dids {
			if !did.IsDir() || !strings.HasPrefix(did.Name(), "did:") {
				continue
			}
			for _, name := range []string{"store.sqlite", "key"} {
				host := filepath.Join(actorsHost, shard.Name(), did.Name(), name)
				if _, err := os.Stat(host); err != nil {
					continue
				}
				jobs = append(jobs, job{
					From: path.Join(s.ActorsDir, shard.Name(), did.Name(), name),
					To:   path.Join("actors", shard.Name(), did.Name(), name),
					host: host,
				})
			}
		}
	}
	return jobs, nil
}

// Snapshots copies the databases into the work directory and checks each
// copy.
func (s *Source) Snapshots(ctx context.Context) ([]Snapshot, error) {
	jobs, err := s.jobs()
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, errors.New("no databases were found")
	}
	if err := os.MkdirAll(s.WorkDirHost, 0o700); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(jobs)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(s.WorkDirHost, "jobs.json"), raw, 0o600); err != nil {
		return nil, err
	}

	snapshots, err := s.Runtime.Snapshot(ctx, s, path.Join(s.WorkDir, "jobs.json"), path.Join(s.WorkDir, "snapshot"))
	if err != nil {
		return nil, fmt.Errorf("the databases could not be copied: %w", err)
	}
	if len(snapshots) != len(jobs) {
		return nil, fmt.Errorf("%d of %d files were copied", len(snapshots), len(jobs))
	}
	for _, snap := range snapshots {
		if snap.Check != "ok" {
			return nil, fmt.Errorf("the copy of %s failed its integrity check: %s", snap.Path, snap.Check)
		}
	}
	return snapshots, nil
}

// dataBytes is the size of every database the PDS holds.
func (s *Source) dataBytes() int64 {
	jobs, err := s.jobs()
	if err != nil {
		return 0
	}
	var total int64
	for _, j := range jobs {
		if !strings.HasSuffix(j.To, ".sqlite") {
			continue
		}
		if info, err := os.Stat(j.host); err == nil {
			total += info.Size()
		}
	}
	return total
}

// snapshotDirHost is where the snapshots are on this machine.
func (s *Source) snapshotDirHost() string { return filepath.Join(s.WorkDirHost, "snapshot") }
