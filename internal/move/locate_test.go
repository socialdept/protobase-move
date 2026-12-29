package move

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// noDocker is a machine without docker.
type noDocker struct{}

func (noDocker) Run(context.Context, ...string) (string, error) { return "", errNoDocker }

// pdsData lays out a PDS's data directory: an account database, one actor
// store and one blob.
func pdsData(t *testing.T, dir string) {
	t.Helper()
	for path, contents := range map[string]string{
		"data/account.sqlite":                                  "accounts",
		"data/actors/ab/" + testDID + "/store.sqlite":          "repo",
		"data/actors/ab/" + testDID + "/key":                   "key",
		"blocks/" + testDID + "/" + blobCID([]byte("picture")): "picture",
	} {
		full := filepath.Join(dir, filepath.FromSlash(path))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(contents), 0o600)
	}
}

const composeEnv = "PDS_HOSTNAME=pds.example.com,PDS_DATA_DIRECTORY=/pds/data,PDS_BLOBSTORE_DISK_LOCATION=/pds/blocks,PDS_JWT_SECRET=x"

func composeDocker(t *testing.T, name string) *fakeDocker {
	dir := t.TempDir()
	pdsData(t, dir)
	return &fakeDocker{dir: dir, running: true, name: name, env: strings.Split(composeEnv, ","), snapshot: map[string]string{}}
}

func otherContainer(name, image string, env ...string) map[string]any {
	return map[string]any{
		"Name":   "/" + name,
		"Config": map[string]any{"Image": image, "Env": env},
		"Mounts": []map[string]string{},
		"State":  map[string]bool{"Running": true},
	}
}

func locate(o LocateOptions) (*Source, string, error) {
	out := &bytes.Buffer{}
	if o.Out == nil {
		o.Out = out
	}
	if o.In == nil {
		o.In = strings.NewReader("")
	}
	if o.procRoot == "" {
		o.procRoot = "/nonexistent"
	}
	if o.envFiles == nil {
		o.envFiles = []string{}
	}
	s, err := Locate(context.Background(), o)
	return s, out.String(), err
}

func TestFindsAComposeContainerByItsImageWithNoEnvFile(t *testing.T) {
	docker := composeDocker(t, "pds-pds-1")
	docker.others = []map[string]any{otherContainer("caddy", "caddy:2"), otherContainer("postgres", "postgres:16", "POSTGRES_PASSWORD=x")}

	s, _, err := locate(LocateOptions{Docker: docker})
	if err != nil {
		t.Fatal(err)
	}
	if s.Hostname != "pds.example.com" || s.Runtime.Describe() != "container pds-pds-1" {
		t.Fatalf("found %s in %s", s.Hostname, s.Runtime.Describe())
	}
	if s.BlobDirHost != filepath.Join(docker.dir, "blocks") || s.Env["PDS_JWT_SECRET"] != "x" {
		t.Fatalf("blobs at %s, env %v", s.BlobDirHost, s.Env)
	}
	if !strings.Contains(sealable(s.Env), "PDS_JWT_SECRET=x") {
		t.Fatal("the container's environment is not what gets sealed")
	}
}

func TestTheContainersEnvironmentWinsOverItsEnvFile(t *testing.T) {
	docker := composeDocker(t, "pds")
	os.WriteFile(filepath.Join(docker.dir, "pds.env"), []byte("PDS_HOSTNAME=old.example.com\nPDS_ADMIN_PASSWORD=from-file\n"), 0o600)

	s, _, err := locate(LocateOptions{Docker: docker})
	if err != nil {
		t.Fatal(err)
	}
	if s.Hostname != "pds.example.com" || s.Env["PDS_ADMIN_PASSWORD"] != "from-file" {
		t.Fatalf("hostname %s, admin password %q", s.Hostname, s.Env["PDS_ADMIN_PASSWORD"])
	}
}

func TestLeavesOtherServersOut(t *testing.T) {
	docker := composeDocker(t, "pds")
	docker.others = []map[string]any{otherContainer("cocoon", "ghcr.io/haileyok/cocoon:latest", "PDS_HOSTNAME=other.example.com")}

	s, _, err := locate(LocateOptions{Docker: docker})
	if err != nil || s.Hostname != "pds.example.com" {
		t.Fatalf("found %v, %v", s, err)
	}
}

func TestSeveralPdsesAreListedWhenNothingCanBeAsked(t *testing.T) {
	docker := composeDocker(t, "pds")
	docker.others = []map[string]any{otherContainer("staging", "ghcr.io/bluesky-social/pds:0.4", "PDS_HOSTNAME=staging.example.com")}

	_, _, err := locate(LocateOptions{Docker: docker})
	if err == nil || !strings.Contains(err.Error(), "pds.example.com, container pds") || !strings.Contains(err.Error(), "staging.example.com") || !strings.Contains(err.Error(), "--container") {
		t.Fatalf("got %v", err)
	}
}

func TestAsksWhichPdsWhenThereAreSeveral(t *testing.T) {
	docker := composeDocker(t, "pds")
	docker.others = []map[string]any{otherContainer("staging", "ghcr.io/bluesky-social/pds:0.4", "PDS_HOSTNAME=staging.example.com")}

	s, out, err := locate(LocateOptions{Docker: docker, Interactive: true, In: strings.NewReader("9\n1\n")})
	if err != nil || s.Hostname != "pds.example.com" {
		t.Fatalf("found %v, %v\n%s", s, err, out)
	}
	if strings.Count(out, "Enter the number") != 2 {
		t.Fatalf("did not ask again after a wrong number:\n%s", out)
	}
}

func TestInputEndingBeforeAChoiceListsThem(t *testing.T) {
	docker := composeDocker(t, "pds")
	docker.others = []map[string]any{otherContainer("staging", "ghcr.io/bluesky-social/pds:0.4", "PDS_HOSTNAME=staging.example.com")}

	_, _, err := locate(LocateOptions{Docker: docker, Interactive: true, In: strings.NewReader("")})
	if err == nil || !strings.Contains(err.Error(), "--container") {
		t.Fatalf("got %v", err)
	}
}

func TestAServerConnectedBeforeIsChosenWithoutAsking(t *testing.T) {
	docker := composeDocker(t, "pds")
	docker.others = []map[string]any{otherContainer("staging", "ghcr.io/bluesky-social/pds:0.4", "PDS_HOSTNAME=staging.example.com")}

	s, _, err := locate(LocateOptions{Docker: docker, Known: func(h string) bool { return h == "pds.example.com" }})
	if err != nil || s.Hostname != "pds.example.com" {
		t.Fatalf("found %v, %v", s, err)
	}
	if !strings.Contains(strings.Join(s.Found, "\n"), "Chosen from 2 PDSes on this machine as the one connected before") {
		t.Fatalf("did not say why:\n%s", strings.Join(s.Found, "\n"))
	}
}

func TestDataInsideTheContainerIsRefused(t *testing.T) {
	docker := composeDocker(t, "pds")
	docker.env = []string{"PDS_HOSTNAME=pds.example.com", "PDS_DATA_DIRECTORY=/var/data", "PDS_BLOBSTORE_DISK_LOCATION=/pds/blocks"}

	_, _, err := locate(LocateOptions{Docker: docker})
	if err == nil || !strings.Contains(err.Error(), "not mounted from this machine") {
		t.Fatalf("got %v", err)
	}
}

func TestEachDatabaseLocationIsReadLikeThePdsReadsIt(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{"accounts/main.sqlite", "stores/ab/" + testDID + "/store.sqlite", "seq.sqlite"} {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755)
		os.WriteFile(filepath.Join(dir, path), []byte("x"), 0o600)
	}
	s, err := newSource(map[string]string{
		"PDS_HOSTNAME":                "PDS.Example.com.",
		"PDS_ACCOUNT_DB_LOCATION":     dir + "/accounts/main.sqlite",
		"PDS_SEQUENCER_DB_LOCATION":   "seq.sqlite",
		"PDS_ACTOR_STORE_DIRECTORY":   dir + "/stores",
		"PDS_BLOBSTORE_DISK_LOCATION": "blocks",
	}, sameMachine, dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Hostname != "pds.example.com" || s.SequencerDB != dir+"/seq.sqlite" || s.BlobDirHost != dir+"/blocks" {
		t.Fatalf("hostname %s, sequencer %s, blobs %s", s.Hostname, s.SequencerDB, s.BlobDirHost)
	}
	jobs, _ := s.jobs()
	var staged []string
	for _, j := range jobs {
		staged = append(staged, j.To)
	}
	want := "account.sqlite sequencer.sqlite actors/ab/" + testDID + "/store.sqlite"
	if strings.Join(staged, " ") != want {
		t.Fatalf("staged %v", staged)
	}
}

// fakeProc lays out /proc entries for a process with env, in cgroup, run
// from cwd.
func fakeProc(t *testing.T, root string, pid int, env []string, cgroup, cwd string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "environ"), []byte(strings.Join(env, "\x00")+"\x00"), 0o600)
	os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o600)
	os.Symlink(cwd, filepath.Join(dir, "cwd"))
	os.Symlink("/usr/bin/node", filepath.Join(dir, "exe"))
}

func TestFindsASystemdPdsOutsideDocker(t *testing.T) {
	install := t.TempDir()
	pdsData(t, install)
	proc := t.TempDir()
	env := []string{"PDS_HOSTNAME=pds.example.com", "PDS_DATA_DIRECTORY=data", "PDS_BLOBSTORE_DISK_LOCATION=blocks", "PDS_PORT=2583"}
	fakeProc(t, proc, 400, env, "0::/system.slice/bluesky-pds.service\n", install)
	fakeProc(t, proc, 401, env, "0::/system.slice/bluesky-pds.service\n", install)
	fakeProc(t, proc, 500, []string{"PDS_HOSTNAME=inside.example.com"}, "0::/system.slice/docker-abc.scope\n", "/app")
	fakeProc(t, proc, 600, []string{"HOME=/root"}, "0::/user.slice\n", "/root")

	s, _, err := locate(LocateOptions{Docker: noDocker{}, procRoot: proc})
	if err != nil {
		t.Fatal(err)
	}
	r := s.Runtime.(*processRuntime)
	if r.unit != "bluesky-pds.service" || r.pid != 401 || s.Port != 2583 || r.appDir != install {
		t.Fatalf("unit %s, pid %d, port %d, dir %s", r.unit, r.pid, s.Port, r.appDir)
	}
	if s.AccountDB != install+"/data/account.sqlite" || s.BlobDirHost != install+"/blocks" {
		t.Fatalf("account %s, blobs %s", s.AccountDB, s.BlobDirHost)
	}
}

func TestAUserServiceOfThisUserIsUsed(t *testing.T) {
	if unit, user := unitOf("0::/user.slice/user-1000.slice/user@1000.service/app.slice/pds.service\n"); unit != "pds.service" || !user {
		t.Fatalf("got %s, %v", unit, user)
	}
	if unit, user := unitOf("0::/system.slice/pds.service\n"); unit != "pds.service" || user {
		t.Fatalf("got %s, %v", unit, user)
	}
	r := &processRuntime{unit: "pds.service", userUnit: true}
	if got := strings.Join(r.systemctl("stop"), " "); got != "--user stop pds.service" {
		t.Fatalf("got %s", got)
	}
}

func TestServiceSelectsThePdsItRuns(t *testing.T) {
	install := t.TempDir()
	pdsData(t, install)
	proc := t.TempDir()
	fakeProc(t, proc, 400, []string{"PDS_HOSTNAME=a.example.com", "PDS_DATA_DIRECTORY=data", "PDS_BLOBSTORE_DISK_LOCATION=blocks"}, "0::/system.slice/pds-a.service\n", install)
	fakeProc(t, proc, 500, []string{"PDS_HOSTNAME=b.example.com", "PDS_DATA_DIRECTORY=data", "PDS_BLOBSTORE_DISK_LOCATION=blocks"}, "0::/system.slice/pds-b.service\n", install)

	s, _, err := locate(LocateOptions{Docker: noDocker{}, procRoot: proc, Service: "pds-b"})
	if err != nil || s.Hostname != "b.example.com" || s.Runtime.Describe() != "systemd unit pds-b.service" {
		t.Fatalf("found %v, %v", s, err)
	}
	if _, _, err := locate(LocateOptions{Docker: noDocker{}, procRoot: proc, Service: "pds-c"}); err == nil || !strings.Contains(err.Error(), "pds-c.service") {
		t.Fatalf("got %v", err)
	}
}

func TestAsksWherePdsIsWhenNoneIsFound(t *testing.T) {
	install := t.TempDir()
	pdsData(t, install)
	file := filepath.Join(install, "pds.env")
	os.WriteFile(file, []byte("PDS_HOSTNAME=pds.example.com\nPDS_DATA_DIRECTORY="+install+"/data\nPDS_BLOBSTORE_DISK_LOCATION="+install+"/blocks\n"), 0o600)

	_, _, err := locate(LocateOptions{Docker: noDocker{}})
	if err == nil || !strings.Contains(err.Error(), "No PDS was found") || !strings.Contains(err.Error(), "Docker is not installed") || !strings.Contains(err.Error(), "--env") {
		t.Fatalf("got %v", err)
	}

	s, out, err := locate(LocateOptions{Docker: noDocker{}, Interactive: true, In: strings.NewReader(file + "\n")})
	if err != nil || s.Hostname != "pds.example.com" || !strings.Contains(out, "Enter the PDS container's name") {
		t.Fatalf("found %v, %v\n%s", s, err, out)
	}
}

func TestFindsAStoppedPdsByItsEnvFile(t *testing.T) {
	install := t.TempDir()
	pdsData(t, install)
	file := filepath.Join(install, "pds.env")
	os.WriteFile(file, []byte("PDS_HOSTNAME=pds.example.com\nPDS_DATA_DIRECTORY=data\nPDS_BLOBSTORE_DISK_LOCATION=blocks\n"), 0o600)

	s, _, err := locate(LocateOptions{Docker: noDocker{}, envFiles: []string{filepath.Join(t.TempDir(), "missing.env"), file}})
	if err != nil || s.AccountDB != install+"/data/account.sqlite" {
		t.Fatalf("found %v, %v", s, err)
	}
}

func TestDockerItCannotUseIsSaid(t *testing.T) {
	_, _, err := locate(LocateOptions{Docker: deniedDocker{}})
	if err == nil || !strings.Contains(err.Error(), "docker group") {
		t.Fatalf("got %v", err)
	}
}

type deniedDocker struct{}

func (deniedDocker) Run(context.Context, ...string) (string, error) {
	return "", errors.New("docker ps: permission denied while trying to connect to the Docker daemon socket")
}

func TestAProcessIsAskedForItsStatusOverHTTP(t *testing.T) {
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/_health":
			fmt.Fprint(w, `{"version":"0.4.600"}`)
		case "/xrpc/com.atproto.sync.listRepos":
			if r.URL.Query().Get("cursor") == "" {
				fmt.Fprint(w, `{"cursor":"next","repos":[{},{}]}`)
				return
			}
			fmt.Fprint(w, `{"repos":[{}]}`)
		}
	}))
	defer pds.Close()
	u, _ := url.Parse(pds.URL)
	port, _ := strconv.Atoi(u.Port())

	r := &processRuntime{port: port}
	status, err := r.Status(context.Background(), nil)
	if err != nil || status.Version != "0.4.600" || status.Repos != 3 {
		t.Fatalf("got %+v, %v", status, err)
	}
	if running, _ := r.Running(context.Background()); !running {
		t.Fatal("a PDS answering its health check is not running")
	}
}

func TestAProcessWithNoWayToStopItIsNotStoppedBlind(t *testing.T) {
	r := &processRuntime{port: 1}
	if err := r.Stop(context.Background()); err == nil || !strings.Contains(err.Error(), "--service") {
		t.Fatalf("got %v", err)
	}
}

func TestSnapshotsWithSqlite3(t *testing.T) {
	sqlite, ok := sqlite3(context.Background())
	if !ok {
		t.Skip("no sqlite3 3.27 or later")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "account.sqlite")
	if out, err := exec.Command(sqlite, db, "PRAGMA journal_mode=WAL", "create table account (did text)", "insert into account values ('"+testDID+"')").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	key := filepath.Join(dir, "key")
	os.WriteFile(key, []byte("secret"), 0o600)
	jobsFile := filepath.Join(dir, "jobs.json")
	os.WriteFile(jobsFile, []byte(`[{"from":"`+db+`","to":"account.sqlite"},{"from":"`+key+`","to":"actors/ab/`+testDID+`/key"}]`), 0o600)

	target := filepath.Join(dir, "it's here")
	snaps, err := snapshotWithSQLite(context.Background(), sqlite, jobsFile, target)
	if err != nil || len(snaps) != 2 || snaps[0].Check != "ok" {
		t.Fatalf("got %+v, %v", snaps, err)
	}
	out, _ := exec.Command(sqlite, filepath.Join(target, "account.sqlite"), "select did from account").Output()
	copied, _ := os.ReadFile(filepath.Join(target, "actors", "ab", testDID, "key"))
	if strings.TrimSpace(string(out)) != testDID || string(copied) != "secret" {
		t.Fatalf("copied %q and %q", out, copied)
	}
}
