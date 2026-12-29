package move

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Source is the PDS being moved, as found on this machine.
type Source struct {
	Container string
	Image     string
	Running   bool

	// Mounts map a path in the container to one on this machine.
	Mounts []mount

	// EnvPath is pds.env, Env what it holds.
	EnvPath string
	Env     map[string]string

	Hostname string

	// DataDir is PDS_DATA_DIRECTORY, in the container and on this machine.
	DataDir     string
	DataDirHost string

	// BlobDirHost is the disk blob store on this machine, empty when blobs
	// are on S3.
	BlobDirHost string

	// Bucket reads the blob store when it is an S3 bucket, nil on disk.
	Bucket *S3
}

// Find locates the PDS: its container, the directory mounted at /pds, and
// pds.env. dir overrides the directory when the container mounts none.
func Find(ctx context.Context, docker Docker, name, dir string) (*Source, error) {
	c, err := inspect(ctx, docker, name)
	if err != nil {
		return nil, fmt.Errorf("no container named %s was found. Pass --container with the PDS container's name: %w", name, err)
	}
	s := &Source{Container: name, Image: c.Image, Running: c.State.Running, Mounts: c.Mounts}
	if dir != "" {
		s.Mounts = append([]mount{{Source: dir, Destination: "/pds"}}, s.Mounts...)
	}

	pdsDir, ok := s.Host("/pds")
	if !ok {
		return nil, errors.New("the container mounts nothing at /pds. Pass --dir with the directory that holds pds.env")
	}
	s.EnvPath = filepath.Join(pdsDir, "pds.env")
	raw, err := os.ReadFile(s.EnvPath)
	if err != nil {
		return nil, fmt.Errorf("pds.env could not be read: %w", err)
	}
	s.Env = ParseEnv(string(raw))

	s.Hostname = strings.ToLower(strings.TrimSuffix(s.Env["PDS_HOSTNAME"], "."))
	if s.Hostname == "" {
		return nil, errors.New("pds.env has no PDS_HOSTNAME")
	}

	s.DataDir = s.Env["PDS_DATA_DIRECTORY"]
	if s.DataDir == "" {
		s.DataDir = "/pds"
	}
	if s.DataDirHost, ok = s.Host(s.DataDir); !ok {
		return nil, fmt.Errorf("%s is not mounted from this machine", s.DataDir)
	}

	if location := s.Env["PDS_BLOBSTORE_DISK_LOCATION"]; location != "" {
		if s.BlobDirHost, ok = s.Host(location); !ok {
			return nil, fmt.Errorf("%s is not mounted from this machine", location)
		}
	} else if s.Bucket, err = S3FromEnv(s.Env); err != nil {
		return nil, err
	} else if s.Bucket == nil {
		return nil, errors.New("pds.env sets no blob store")
	}
	return s, nil
}

// Host maps a path in the container to this machine, through the longest
// mount that holds it.
func (s *Source) Host(inContainer string) (string, bool) {
	inContainer = path.Clean(inContainer)
	best, found := "", false
	bestLen := -1
	for _, m := range s.Mounts {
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

// WorkDir is where the tool keeps its snapshots and state, inside the data
// directory so the PDS container can write the snapshots there.
func (s *Source) WorkDir() string { return path.Join(s.DataDir, ".protobase-move") }

func (s *Source) WorkDirHost() string { return filepath.Join(s.DataDirHost, ".protobase-move") }
