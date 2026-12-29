package move

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testSlot  = "abcdefghij12"
	testToken = "pbmv_" + testSlot + "_0123456789abcdefghijABCDEFGHIJ0123456789"
	testDID   = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
)

// fakeDocker plays the PDS container: running until stopped, answering the
// status script, and writing snapshots where the real script would.
type fakeDocker struct {
	mu       sync.Mutex
	dir      string
	running  bool
	repos    int
	commands []string
	snapshot map[string]string

	// name is the PDS container's name, "pds" when empty. noEnvFile leaves
	// pds.env out of the mounts and puts the configuration in the
	// container's environment, the way a Compose file with environment:
	// does. others are more containers on the machine.
	name   string
	env    []string
	others []map[string]any
}

func (d *fakeDocker) pdsName() string {
	if d.name == "" {
		return "pds"
	}
	return d.name
}

func (d *fakeDocker) inspectAll() map[string]map[string]any {
	all := map[string]map[string]any{
		d.pdsName(): {
			"Name":   "/" + d.pdsName(),
			"Config": map[string]any{"Image": "ghcr.io/bluesky-social/pds:0.4", "Env": append([]string{"PDS_PORT=3000", "NODE_ENV=production"}, d.env...), "WorkingDir": "/app"},
			"Mounts": []map[string]string{{"Source": d.dir, "Destination": "/pds"}},
			"State":  map[string]bool{"Running": d.running},
		},
	}
	for _, other := range d.others {
		all[strings.TrimPrefix(other["Name"].(string), "/")] = other
	}
	return all
}

func (d *fakeDocker) Run(_ context.Context, args ...string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.commands = append(d.commands, args[0])
	switch args[0] {
	case "ps":
		var names []string
		for name := range d.inspectAll() {
			names = append(names, name)
		}
		sort.Strings(names)
		return strings.Join(names, "\n") + "\n", nil
	case "container":
		all := d.inspectAll()
		var found []map[string]any
		for _, name := range args[2:] {
			c, ok := all[name]
			if !ok {
				return "[]", fmt.Errorf("docker container: Error: No such container: %s", name)
			}
			found = append(found, c)
		}
		raw, _ := json.Marshal(found)
		return string(raw), nil
	case "stop":
		d.running = false
		return "", nil
	case "start":
		d.running = true
		return "", nil
	case "exec", "run":
		script := args[len(args)-1]
		if args[0] == "exec" && strings.Contains(strings.Join(args, " "), "listRepos") {
			return resultMarker + fmt.Sprintf(`{"version":"0.4.600","repos":%d}`, d.repos), nil
		}
		if args[0] == "exec" && !d.running {
			return "", fmt.Errorf("container is not running")
		}
		_ = script
		raw, err := os.ReadFile(filepath.Join(d.dir, "data", ".protobase-move", "jobs.json"))
		if err != nil {
			return "", err
		}
		var jobs []job
		json.Unmarshal(raw, &jobs)
		var results []Snapshot
		for _, j := range jobs {
			contents, ok := d.snapshot[j.To]
			if !ok {
				continue
			}
			full := filepath.Join(d.dir, "data", ".protobase-move", "snapshot", filepath.FromSlash(j.To))
			os.MkdirAll(filepath.Dir(full), 0o755)
			os.WriteFile(full, []byte(contents), 0o644)
			results = append(results, Snapshot{Path: j.To, Check: "ok"})
		}
		out, _ := json.Marshal(results)
		return resultMarker + string(out), nil
	}
	return "", fmt.Errorf("unexpected docker %v", args)
}

// write sets one of the PDS's files, on disk and in what a snapshot copies.
func (d *fakeDocker) write(path, contents string) {
	d.snapshot[path] = contents
	full := filepath.Join(d.dir, "data", filepath.FromSlash(path))
	os.MkdirAll(filepath.Dir(full), 0o755)
	os.WriteFile(full, []byte(contents), 0o644)
}

// remove deletes one of the PDS's files.
func (d *fakeDocker) remove(path string) {
	delete(d.snapshot, path)
	os.Remove(filepath.Join(d.dir, "data", filepath.FromSlash(path)))
}

// controlPlane plays Protobase's move API.
type controlPlane struct {
	mu        sync.Mutex
	phase     string
	seal      string
	sealed    string
	repos     int
	failWith  string
	pointed   bool
	unproven  bool
	rolledBak bool
	progress  []Progress
	report    Report
}

func (c *controlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		w.WriteHeader(401)
		return
	}
	switch r.URL.Path {
	case "/api/move/report":
		json.NewDecoder(r.Body).Decode(&c.report)
		if c.phase == "waiting" {
			c.phase = "copying"
		}
	case "/api/move/progress":
		var p Progress
		json.NewDecoder(r.Body).Decode(&p)
		c.progress = append(c.progress, p)
	case "/api/move/import":
		var body struct {
			SealedEnv string `json:"sealed_env"`
			Repos     int    `json:"repos"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		c.sealed, c.repos = body.SealedEnv, body.Repos
		c.phase = "importing"
	case "/api/move/rollback":
		c.rolledBak = true
		c.phase = "copying"
	case "/api/move":
		if c.phase == "importing" {
			c.phase = "done"
			if c.failWith != "" {
				c.phase = "failed"
			}
		}
	}
	records := []Record{{Type: "CNAME", Name: "pds.example.com", Value: "k7m2x9qa.pds.protobase.network"}}
	if c.pointed {
		records = []Record{}
	}
	var proof *Record
	if c.unproven {
		proof = &Record{Type: "TXT", Name: "_protobase.pds.example.com", Value: "protobase-verification=abc"}
	}
	json.NewEncoder(w).Encode(map[string]any{
		"slot": testSlot, "hostname": "pds.example.com", "phase": c.phase, "error": c.failWith,
		"seal_key": c.seal, "records": records, "upload_url": "", "hostname_proof": proof,
		"progress": []map[string]string{{"at": "now", "message": "Phase " + c.phase}},
	})
}

type memBlobs struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (b *memBlobs) Has(_ context.Context, key string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objects[key]
	return ok, nil
}

func (b *memBlobs) Put(_ context.Context, key string, body io.ReadSeeker, _ int64, _, _ string) error {
	raw, _ := io.ReadAll(body)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key] = raw
	return nil
}

type world struct {
	mover   *Mover
	docker  *fakeDocker
	plane   *controlPlane
	blobs   *memBlobs
	staging string
	secret  *ecdh.PrivateKey
	out     *bytes.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWithEnv(t, "PDS_BLOBSTORE_DISK_LOCATION=/pds/blocks\n")
}

// newWorldWithEnv is a world whose pds.env names its blob store with env.
func newWorldWithEnv(t *testing.T, env string) *world {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "pds.env"), []byte("PDS_HOSTNAME=pds.example.com\nPDS_DATA_DIRECTORY=/pds/data\n"+env+"PDS_JWT_SECRET=x\n"), 0o600)
	for _, contents := range []string{"first picture", "second picture"} {
		path := filepath.Join(dir, "blocks", testDID, blobCID([]byte(contents)))
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(contents), 0o644)
	}
	os.MkdirAll(filepath.Join(dir, "data"), 0o755)

	secret, _ := ecdh.X25519().GenerateKey(rand.Reader)
	plane := &controlPlane{phase: "waiting", seal: base64.StdEncoding.EncodeToString(secret.PublicKey().Bytes())}
	api := httptest.NewServer(plane)
	t.Cleanup(api.Close)

	blobs := &memBlobs{objects: map[string][]byte{}}
	staging := t.TempDir()
	edge := httptest.NewServer(newFakeEdge(testToken, testSlot, staging, blobs))
	t.Cleanup(edge.Close)

	docker := &fakeDocker{dir: dir, running: true, repos: 2, snapshot: map[string]string{
		"account.sqlite":                         "accounts v1",
		"actors/ab/" + testDID + "/store.sqlite": "repo v1",
		"actors/ab/" + testDID + "/key":          "key",
	}}
	out := &bytes.Buffer{}
	client := &Client{API: api.URL, UploadURL: edge.URL + uploadPrefix, Token: testToken}
	for path, contents := range docker.snapshot {
		docker.write(path, contents)
	}
	mover, err := New(context.Background(), client, LocateOptions{Docker: docker, Container: "pds"}, out, strings.NewReader("yes\n"))
	if err != nil {
		t.Fatal(err)
	}
	mover.Poll = time.Millisecond
	return &world{mover: mover, docker: docker, plane: plane, blobs: blobs, staging: staging, secret: secret, out: out}
}

func TestPrecopySendsBlobsAndDatabasesOnce(t *testing.T) {
	w := newWorld(t)

	if err := w.mover.Precopy(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	if len(w.blobs.objects) != 2 {
		t.Fatalf("stored %d blobs", len(w.blobs.objects))
	}
	staged, _ := os.ReadFile(filepath.Join(w.staging, testSlot, "data", "actors", "ab", testDID, "store.sqlite"))
	if string(staged) != "repo v1" || w.plane.phase != "copying" {
		t.Fatalf("staged %q, phase %s", staged, w.plane.phase)
	}

	w.out.Reset()
	w.docker.write("account.sqlite", "accounts v2")
	w.docker.remove("actors/ab/" + testDID + "/key")
	if err := w.mover.Precopy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.out.String(), "2 found, 0 to upload") || !strings.Contains(w.out.String(), "2 files, 1 uploaded, 1 removed") {
		t.Fatalf("second run:\n%s", w.out)
	}
}

func TestConnectReportsTheServerAndCopiesNothing(t *testing.T) {
	w := newWorld(t)

	if err := w.mover.Connect(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	if w.plane.phase != "copying" || len(w.blobs.objects) != 0 || len(w.plane.progress) != 0 {
		t.Fatalf("phase %s, %d blobs, %d progress reports", w.plane.phase, len(w.blobs.objects), len(w.plane.progress))
	}
	if !strings.Contains(w.out.String(), "2 blobs") {
		t.Fatalf("output:\n%s", w.out)
	}
}

func TestReportsEveryDatabaseButItsOwnWork(t *testing.T) {
	w := newWorld(t)
	data := filepath.Join(w.docker.dir, "data")
	for path, size := range map[string]int{"account.sqlite": 10, "actors/ab/" + testDID + "/store.sqlite": 100, ".protobase-move/snapshot/account.sqlite": 1000, "actors/ab/" + testDID + "/key": 5} {
		os.MkdirAll(filepath.Dir(filepath.Join(data, path)), 0o755)
		os.WriteFile(filepath.Join(data, path), make([]byte, size), 0o644)
	}

	if err := w.mover.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.plane.report.DataBytes != 110 {
		t.Fatalf("reported %d bytes of databases", w.plane.report.DataBytes)
	}
}

func TestPrecopyReportsWhatEachRunSent(t *testing.T) {
	w := newWorld(t)

	if err := w.mover.Precopy(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := w.plane.progress[len(w.plane.progress)-1]
	if !first.Finished || first.Error != "" || first.Kind != "precopy" {
		t.Fatalf("final report %+v", first)
	}
	if first.Media != (Count{FilesDone: 2, FilesTotal: 2, BytesDone: 27, BytesTotal: 27}) || first.Databases.FilesDone != 3 || first.Databases.FilesTotal != 3 {
		t.Fatalf("first run sent %+v and %+v", first.Media, first.Databases)
	}

	w.docker.write("account.sqlite", "accounts v2")
	if err := w.mover.Precopy(context.Background()); err != nil {
		t.Fatal(err)
	}
	second := w.plane.progress[len(w.plane.progress)-1]
	if second.Run == first.Run || second.Media.FilesTotal != 0 || second.Databases != (Count{FilesDone: 1, FilesTotal: 1, BytesDone: 11, BytesTotal: 11}) {
		t.Fatalf("second run %+v", second)
	}
}

func TestAFailedUploadIsReportedAndNotCountedTwice(t *testing.T) {
	w := newWorld(t)
	defer func(d time.Duration) { retryDelay = d }(retryDelay)
	retryDelay = time.Millisecond
	// The edge reads every upload in full, then refuses it.
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer refusing.Close()
	w.mover.Client.UploadURL = refusing.URL

	err := w.mover.Precopy(context.Background())

	final := w.plane.progress[len(w.plane.progress)-1]
	if err == nil || !final.Finished || final.Error == "" || final.Media.BytesDone != 0 {
		t.Fatalf("err %v, final %+v", err, final)
	}
}

func TestCutoverStopsSealsAndHandsOver(t *testing.T) {
	w := newWorld(t)
	w.mover.Precopy(context.Background())

	if err := w.mover.Cutover(context.Background(), false); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	if w.docker.running {
		t.Fatal("the old PDS runs again after a finished move")
	}
	env, err := open(w.secret.Bytes(), w.plane.sealed)
	if err != nil || !strings.Contains(string(env), "PDS_HOSTNAME=pds.example.com") || w.plane.repos != 2 {
		t.Fatalf("sealed %q %v, repos %d", env, err, w.plane.repos)
	}
	if strings.Contains(string(env), "PDS_DATA_DIRECTORY") || !strings.Contains(string(env), "PDS_JWT_SECRET=x") {
		t.Fatalf("sealed more or less than Protobase reads: %q", env)
	}
	if !strings.Contains(w.out.String(), "CNAME  pds.example.com  k7m2x9qa.pds.protobase.network") {
		t.Fatalf("no routing instructions:\n%s", w.out)
	}
}

func TestCutoverAsksForNoRecordsOnceTheHostnamePointsHere(t *testing.T) {
	w := newWorld(t)
	w.plane.pointed = true
	w.mover.Precopy(context.Background())

	if err := w.mover.Cutover(context.Background(), false); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	if strings.Contains(w.out.String(), "Point ") || strings.Contains(w.out.String(), "CNAME") {
		t.Fatalf("asked for records the hostname does not need:\n%s", w.out)
	}
}

func TestCutoverStartsThePdsAgainWhenTheImportFails(t *testing.T) {
	w := newWorld(t)
	w.mover.Precopy(context.Background())
	w.plane.failWith = "The server has 1 repos where the old one had 2."

	err := w.mover.Cutover(context.Background(), true)

	if err == nil || !strings.Contains(err.Error(), "1 repos") || !w.docker.running {
		t.Fatalf("err %v, running %v", err, w.docker.running)
	}
}

func TestCutoverNeedsYes(t *testing.T) {
	w := newWorld(t)
	w.mover.Precopy(context.Background())
	w.mover.In = strings.NewReader("no\n")

	if err := w.mover.Cutover(context.Background(), false); err == nil || !w.docker.running {
		t.Fatalf("err %v, running %v", err, w.docker.running)
	}
}

func TestRollbackStartsThePdsAgain(t *testing.T) {
	w := newWorld(t)
	w.docker.running = false

	if err := w.mover.Rollback(context.Background()); err != nil || !w.plane.rolledBak || !w.docker.running {
		t.Fatalf("err %v, rolled back %v, running %v", err, w.plane.rolledBak, w.docker.running)
	}
}

func TestMapsContainerPathsThroughTheLongestMount(t *testing.T) {
	s := &Source{hostPath: mountMapper([]mount{{Source: "/srv/pds", Destination: "/pds"}, {Source: "/mnt/blobs", Destination: "/pds/blocks"}})}
	for in, want := range map[string]string{"/pds/data": "/srv/pds/data", "/pds/blocks/x": "/mnt/blobs/x", "/pds": "/srv/pds"} {
		if got, ok := s.Host(in); !ok || got != want {
			t.Fatalf("%s: got %s", in, got)
		}
	}
	if _, ok := s.Host("/etc"); ok {
		t.Fatal("mapped an unmounted path")
	}
}

func TestCutoverAsksForTheHostnameProofBeforeStoppingAnything(t *testing.T) {
	w := newWorld(t)
	w.mover.Precopy(context.Background())
	w.plane.unproven = true

	err := w.mover.Cutover(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "Nothing changed") {
		t.Fatalf("got %v", err)
	}
	if !w.docker.running || w.plane.sealed != "" {
		t.Fatal("the old PDS was stopped or the import started without the proof")
	}
	if !strings.Contains(w.out.String(), "TXT  _protobase.pds.example.com  protobase-verification=abc") {
		t.Fatalf("no record shown:\n%s", w.out)
	}
}
