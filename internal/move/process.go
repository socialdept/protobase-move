package move

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var execLookPath = exec.LookPath

// processRuntime runs the PDS as a process on this machine: under systemd,
// another supervisor, or by hand.
type processRuntime struct {
	pid  int
	port int

	// unit is the systemd service running it, when there is one, and
	// userUnit says it is a user service of this user.
	unit     string
	userUnit bool

	// stopCommand and startCommand stop and start it when there is no unit.
	stopCommand, startCommand string

	// node and appDir run the PDS's own better-sqlite3 when the machine has
	// no sqlite3.
	node, appDir string

	in          io.Reader
	out         io.Writer
	interactive bool
	http        *http.Client

	// wait is how long a stop or start by hand is waited for.
	wait time.Duration
}

func (r *processRuntime) Describe() string {
	switch {
	case r.unit != "" && r.userUnit:
		return "systemd user unit " + r.unit
	case r.unit != "":
		return "systemd unit " + r.unit
	case r.pid != 0:
		return "process " + strconv.Itoa(r.pid)
	default:
		return "the PDS on port " + strconv.Itoa(r.port)
	}
}

func (r *processRuntime) Running(ctx context.Context) (bool, error) {
	if r.unit != "" {
		return exec.CommandContext(ctx, "systemctl", r.systemctl("is-active", "--quiet")...).Run() == nil, nil
	}
	return r.answers(ctx), nil
}

// answers reports whether the PDS answers its health check.
func (r *processRuntime) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.base()+"_health", nil)
	res, err := r.client().Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusOK
}

func (r *processRuntime) Stop(ctx context.Context) error {
	switch {
	case r.unit != "":
		return run(ctx, "systemctl", r.systemctl("stop")...)
	case r.stopCommand != "":
		return run(ctx, "sh", "-c", r.stopCommand)
	}
	return r.byHand(ctx, false)
}

func (r *processRuntime) Start(ctx context.Context) error {
	switch {
	case r.unit != "":
		return run(ctx, "systemctl", r.systemctl("start")...)
	case r.startCommand != "":
		return run(ctx, "sh", "-c", r.startCommand)
	}
	return r.byHand(ctx, true)
}

// byHand asks for the PDS to be started or stopped, and waits until its
// health check says so.
func (r *processRuntime) byHand(ctx context.Context, start bool) error {
	verb, flag := "stop", "--stop-command"
	if start {
		verb, flag = "start", "--start-command"
	}
	if !r.interactive {
		return fmt.Errorf("protobase-move cannot %s this PDS by itself. Pass --service with its systemd unit, or %s", verb, flag)
	}
	fmt.Fprintf(r.out, "%s the PDS now. protobase-move waits until it %s answering on port %d.\n",
		strings.ToUpper(verb[:1])+verb[1:], map[bool]string{true: "starts", false: "stops"}[start], r.port)
	deadline := time.Now().Add(r.wait)
	for time.Now().Before(deadline) {
		if r.answers(ctx) == start {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("the PDS did not %s within %s", verb, r.wait)
}

// systemctl is the arguments to run a systemctl command on the unit.
func (r *processRuntime) systemctl(args ...string) []string {
	if r.userUnit {
		args = append([]string{"--user"}, args...)
	}
	return append(args, r.unit)
}

func (r *processRuntime) base() string {
	return "http://127.0.0.1:" + strconv.Itoa(r.port) + "/xrpc/"
}

func (r *processRuntime) client() *http.Client {
	if r.http != nil {
		return r.http
	}
	return http.DefaultClient
}

// Status asks the PDS for its version and counts its repos.
func (r *processRuntime) Status(ctx context.Context, _ *Source) (Status, error) {
	var health struct {
		Version string `json:"version"`
	}
	if err := r.get(ctx, "_health", nil, &health); err != nil {
		return Status{}, fmt.Errorf("the PDS on port %d did not answer: %w", r.port, err)
	}
	status := Status{Version: health.Version}
	cursor := ""
	for {
		query := url.Values{"limit": {"1000"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var page struct {
			Cursor string            `json:"cursor"`
			Repos  []json.RawMessage `json:"repos"`
		}
		if err := r.get(ctx, "com.atproto.sync.listRepos", query, &page); err != nil {
			return Status{}, fmt.Errorf("the PDS could not be asked for its repos: %w", err)
		}
		status.Repos += len(page.Repos)
		if len(page.Repos) == 0 || page.Cursor == "" {
			return status, nil
		}
		cursor = page.Cursor
	}
}

func (r *processRuntime) get(ctx context.Context, method string, query url.Values, into any) error {
	target := r.base() + method
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	res, err := r.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", method, res.StatusCode)
	}
	return json.NewDecoder(res.Body).Decode(into)
}

// Snapshot copies the databases with the machine's sqlite3, or with the
// PDS's own better-sqlite3 when there is no recent enough sqlite3.
func (r *processRuntime) Snapshot(ctx context.Context, s *Source, jobsFile, target string) ([]Snapshot, error) {
	if sqlite, ok := sqlite3(ctx); ok {
		return snapshotWithSQLite(ctx, sqlite, jobsFile, target)
	}
	if r.node == "" || r.appDir == "" {
		return nil, errors.New("this machine has no sqlite3 3.27 or later, and the PDS's own install was not found. Install sqlite3 and run it again")
	}
	cmd := exec.CommandContext(ctx, r.node, "-e", snapshotScript, jobsFile, target)
	cmd.Dir = r.appDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %s", err, strings.TrimSpace(stderr.String()))
	}
	var snapshots []Snapshot
	return snapshots, result(stdout.String(), &snapshots)
}

// sqlite3 finds a sqlite3 binary recent enough for VACUUM INTO.
func sqlite3(ctx context.Context) (string, bool) {
	binary, err := exec.LookPath("sqlite3")
	if err != nil {
		return "", false
	}
	out, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		return "", false
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return "", false
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) < 2 {
		return "", false
	}
	major, _ := strconv.Atoi(parts[0])
	minor, _ := strconv.Atoi(parts[1])
	return binary, major > 3 || (major == 3 && minor >= 27)
}

// snapshotWithSQLite does what snapshotScript does, with the sqlite3 binary.
func snapshotWithSQLite(ctx context.Context, sqlite, jobsFile, target string) ([]Snapshot, error) {
	raw, err := os.ReadFile(jobsFile)
	if err != nil {
		return nil, err
	}
	var jobs []job
	if err := json.Unmarshal(raw, &jobs); err != nil {
		return nil, err
	}
	if err := os.RemoveAll(target); err != nil {
		return nil, err
	}
	snapshots := make([]Snapshot, 0, len(jobs))
	for _, j := range jobs {
		to := filepath.Join(target, filepath.FromSlash(j.To))
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return nil, err
		}
		if !strings.HasSuffix(j.To, ".sqlite") {
			if err := copyFile(j.From, to); err != nil {
				return nil, err
			}
			snapshots = append(snapshots, Snapshot{Path: j.To, Check: "ok"})
			continue
		}
		quoted := "'" + strings.ReplaceAll(to, "'", "''") + "'"
		if out, err := exec.CommandContext(ctx, sqlite, "-readonly", j.From, ".timeout 30000", "VACUUM INTO "+quoted).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("%s: %s", j.From, strings.TrimSpace(string(out)))
		}
		out, err := exec.CommandContext(ctx, sqlite, "-readonly", to, "PRAGMA integrity_check").Output()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", to, err)
		}
		snapshots = append(snapshots, Snapshot{Path: j.To, Check: strings.TrimSpace(firstLine(string(out)))})
	}
	return snapshots, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func run(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), strings.TrimSpace(string(out)+" "+err.Error()))
	}
	return nil
}

// readLine reads one line of input.
func readLine(in io.Reader) (string, error) {
	reader, ok := in.(*bufio.Reader)
	if !ok {
		reader = bufio.NewReader(in)
	}
	line, err := reader.ReadString('\n')
	if line == "" && err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}
