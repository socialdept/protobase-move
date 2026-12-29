package move

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// uploadPrefix is where the upload routes live on Protobase.
const uploadPrefix = "/_protobase/move"

// fakeEdge answers the upload routes the way Protobase does: a bearer token
// for one slot, database files staged under the slot with their SHA-256
// checked, and blobs taken only once their bytes match the CID and only for
// accounts whose actor store is staged.
type fakeEdge struct {
	mu      sync.Mutex
	token   string
	slot    string
	staging string
	blobs   *memBlobs
	files   map[string]StagedFile
}

func newFakeEdge(token, slot, staging string, blobs *memBlobs) *fakeEdge {
	return &fakeEdge{token: token, slot: slot, staging: staging, blobs: blobs, files: map[string]StagedFile{}}
}

func (e *fakeEdge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+e.token {
		http.Error(w, `{"message":"The token is not valid for an open import slot."}`, http.StatusUnauthorized)
		return
	}
	route := strings.TrimPrefix(r.URL.Path, uploadPrefix+"/")
	switch {
	case route == "files" && r.Method == http.MethodGet:
		e.list(w)
	case strings.HasPrefix(route, "files/"):
		e.file(w, r, strings.TrimPrefix(route, "files/"))
	case strings.HasPrefix(route, "blobs/"):
		e.blob(w, r, strings.TrimPrefix(route, "blobs/"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (e *fakeEdge) list(w http.ResponseWriter) {
	e.mu.Lock()
	defer e.mu.Unlock()
	files := make([]StagedFile, 0, len(e.files))
	for _, f := range e.files {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	json.NewEncoder(w).Encode(map[string]any{"files": files})
}

func (e *fakeEdge) file(w http.ResponseWriter, r *http.Request, path string) {
	target := filepath.Join(e.staging, e.slot, "data", filepath.FromSlash(path))
	switch r.Method {
	case http.MethodPut:
		raw, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != strings.ToLower(r.Header.Get("X-Content-SHA256")) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		os.MkdirAll(filepath.Dir(target), 0o755)
		os.WriteFile(target, raw, 0o644)
		e.mu.Lock()
		e.files[path] = StagedFile{Path: path, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(raw))}
		e.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case http.MethodDelete:
		os.Remove(target)
		e.mu.Lock()
		delete(e.files, path)
		e.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (e *fakeEdge) blob(w http.ResponseWriter, r *http.Request, rest string) {
	did, cid, _ := strings.Cut(rest, "/")
	if !e.staged(did) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	key := "blocks/" + did + "/" + cid
	has, _ := e.blobs.Has(r.Context(), key)
	switch r.Method {
	case http.MethodHead:
		if has {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	case http.MethodPut:
		raw, _ := io.ReadAll(r.Body)
		if has {
			w.WriteHeader(http.StatusOK)
			return
		}
		if blobCID(raw) != cid {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		e.blobs.Put(r.Context(), key, strings.NewReader(string(raw)), int64(len(raw)), "", "")
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// staged reports whether the slot holds an actor store for the DID.
func (e *fakeEdge) staged(did string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for path := range e.files {
		if strings.HasPrefix(path, "actors/") && strings.Contains(path, "/"+did+"/") {
			return true
		}
	}
	return false
}

// blobCID is the raw-codec CIDv1 of b, as the PDS names blobs on disk.
func blobCID(b []byte) string {
	sum := sha256.Sum256(b)
	return "b" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(append([]byte{1, 0x55, 0x12, 0x20}, sum[:]...)))
}
