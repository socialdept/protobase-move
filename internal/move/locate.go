package move

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// LocateOptions says how to find the PDS. Every field but Docker is
// optional: with none set, Locate searches the machine.
type LocateOptions struct {
	Docker Docker

	// Container names the PDS's container.
	Container string
	// Dir is the directory holding pds.env, when the container mounts none
	// at /pds.
	Dir string
	// EnvFile is the PDS's configuration file, for a PDS outside Docker.
	EnvFile string
	// Service is the systemd unit running a PDS outside Docker.
	Service string
	// StopCommand and StartCommand stop and start a PDS outside Docker that
	// has no systemd unit.
	StopCommand, StartCommand string

	In          io.Reader
	Out         io.Writer
	Interactive bool

	// Known reports whether a hostname was connected before, which settles
	// a choice between several servers.
	Known func(hostname string) bool

	HTTP *http.Client

	// procRoot and envFiles are where processes and configuration files are
	// looked for. Tests point them elsewhere.
	procRoot string
	envFiles []string
}

// commonEnvFiles are where a PDS's configuration usually lives.
var commonEnvFiles = []string{"/pds/pds.env", "/opt/pds/pds.env", "/etc/pds/pds.env", "/srv/pds/pds.env", "/var/lib/pds/pds.env", "/etc/pds.env"}

// otherServers are images that are PDSes, but not the reference one this
// tool copies.
var otherServers = []string{"cocoon", "kakuna", "tranquil", "rsky", "millipds"}

// candidate is a PDS found on this machine.
type candidate struct {
	label    string
	hostname string
	running  bool
	open     func() (*Source, error)
}

// Locate finds the PDS on this machine, asking which one when there are
// several and where it is when there is none.
func Locate(ctx context.Context, o LocateOptions) (*Source, error) {
	if o.procRoot == "" {
		o.procRoot = "/proc"
	}
	if o.envFiles == nil {
		o.envFiles = commonEnvFiles
	}
	if o.In == nil {
		o.In = strings.NewReader("")
	}
	if _, ok := o.In.(*bufio.Reader); !ok {
		o.In = bufio.NewReader(o.In)
	}
	if o.Out == nil {
		o.Out = io.Discard
	}

	switch {
	case o.Container != "":
		return o.fromContainerName(ctx, o.Container)
	case o.EnvFile != "":
		return o.fromEnvFile(o.EnvFile)
	case o.Service != "":
		return o.fromService()
	}

	var notes []string
	cands, err := o.containerCandidates(ctx)
	if err != nil {
		if errors.Is(err, errNoDocker) {
			notes = append(notes, "Docker is not installed.")
		} else {
			notes = append(notes, fmt.Sprintf("Docker could not be asked for its containers: %v. Run protobase-move as root or as a user in the docker group.", err))
		}
	}
	processes, unreadable := o.processCandidates()
	cands = append(cands, processes...)
	if unreadable {
		notes = append(notes, "Some processes could not be read. Run protobase-move as root to find a PDS running outside Docker.")
	}
	if len(cands) == 0 {
		cands = o.envFileCandidates()
	}

	chosen, why, err := o.choose(cands)
	if err != nil {
		return nil, err
	}
	if chosen == nil {
		return o.ask(ctx, notes)
	}
	s, err := chosen.open()
	if err != nil {
		return nil, err
	}
	if why != "" {
		s.Found = append(s.Found, fmt.Sprintf("Chosen from %d PDSes on this machine as %s. --container, --service or --env choose another", len(cands), why))
	}
	return s, nil
}

// choose picks the PDS: the only one, the one connected before, or the only
// one running, and says why when there were several. Otherwise it asks, or
// lists them when it cannot ask.
func (o LocateOptions) choose(cands []candidate) (*candidate, string, error) {
	switch len(cands) {
	case 0:
		return nil, "", nil
	case 1:
		return &cands[0], "", nil
	}
	if o.Known != nil {
		if known := filter(cands, func(c candidate) bool { return o.Known(c.hostname) }); len(known) == 1 {
			return &known[0], "the one connected before", nil
		}
	}
	if running := filter(cands, func(c candidate) bool { return c.running }); len(running) == 1 {
		return &running[0], "the only one running", nil
	}

	var list strings.Builder
	for i, c := range cands {
		state := "stopped"
		if c.running {
			state = "running"
		}
		fmt.Fprintf(&list, "  %d. %s, %s (%s)\n", i+1, c.hostname, c.label, state)
	}
	listed := fmt.Errorf("%d PDSes were found on this machine:\n%sPass --container with the container's name, --service with the systemd unit, or --env with the configuration file's path", len(cands), list.String())
	if !o.Interactive {
		return nil, "", listed
	}
	fmt.Fprintf(o.Out, "%d PDSes were found on this machine:\n%s", len(cands), list.String())
	for {
		fmt.Fprintf(o.Out, "Enter the number of the one to move: ")
		line, err := readLine(o.In)
		if err != nil {
			fmt.Fprintln(o.Out)
			return nil, "", listed
		}
		if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(cands) {
			return &cands[n-1], "", nil
		}
	}
}

// ask asks where the PDS is, when none was found.
func (o LocateOptions) ask(ctx context.Context, notes []string) (*Source, error) {
	why := "No PDS was found on this machine."
	for _, note := range notes {
		why += " " + note
	}
	if !o.Interactive {
		return nil, fmt.Errorf("%s Pass --container with the PDS container's name, or --env with the path to its configuration file", why)
	}
	fmt.Fprintln(o.Out, why)
	fmt.Fprint(o.Out, "Enter the PDS container's name, or the path to its configuration file: ")
	answer, err := readLine(o.In)
	if err != nil || answer == "" {
		return nil, errors.New("no PDS was given")
	}
	if strings.ContainsRune(answer, '/') || strings.HasSuffix(answer, ".env") {
		return o.fromEnvFile(answer)
	}
	return o.fromContainerName(ctx, answer)
}

func filter(cands []candidate, keep func(candidate) bool) []candidate {
	var kept []candidate
	for _, c := range cands {
		if keep(c) {
			kept = append(kept, c)
		}
	}
	return kept
}

// containerCandidates are the containers that look like a reference PDS.
func (o LocateOptions) containerCandidates(ctx context.Context) ([]candidate, error) {
	found, err := allContainers(ctx, o.Docker)
	if err != nil {
		return nil, err
	}
	var cands []candidate
	for _, c := range found {
		if !looksLikePDS(c) {
			continue
		}
		c := c
		env := o.containerEnv(c)
		cands = append(cands, candidate{
			label:    fmt.Sprintf("container %s (%s)", c.Name, c.Image),
			hostname: hostnameOf(env),
			running:  c.Running,
			open:     func() (*Source, error) { return o.fromContainer(c) },
		})
	}
	return cands, nil
}

func looksLikePDS(c *container) bool {
	image := strings.ToLower(c.Image)
	for _, other := range otherServers {
		if strings.Contains(image, other) {
			return false
		}
	}
	_, configured := c.Env["PDS_HOSTNAME"]
	return c.Name == "pds" || strings.Contains(image, "bluesky-social/pds") || configured
}

func hostnameOf(env map[string]string) string {
	if h := strings.TrimSuffix(strings.TrimSpace(env["PDS_HOSTNAME"]), "."); h != "" {
		return strings.ToLower(h)
	}
	return "unknown hostname"
}

func (o LocateOptions) fromContainerName(ctx context.Context, name string) (*Source, error) {
	found, err := inspect(ctx, o.Docker, name)
	if err != nil || len(found) != 1 {
		return nil, fmt.Errorf("no container named %s was found: %v", name, err)
	}
	return o.fromContainer(found[0])
}

// containerEnv is the container's environment, filled in from a pds.env it
// mounts at /pds or that --dir names. The environment is what the PDS reads,
// so it wins over the file.
func (o LocateOptions) containerEnv(c *container) map[string]string {
	env, _ := o.containerEnvWithFile(c)
	return env
}

func (o LocateOptions) containerEnvWithFile(c *container) (map[string]string, string) {
	env := map[string]string{}
	file := ""
	dir := o.Dir
	if dir == "" {
		dir, _ = mountMapper(c.Mounts)("/pds")
	}
	if dir != "" {
		if raw, err := os.ReadFile(filepath.Join(dir, "pds.env")); err == nil {
			file = filepath.Join(dir, "pds.env")
			for k, v := range ParseEnv(string(raw)) {
				env[k] = v
			}
		}
	}
	for k, v := range c.Env {
		env[k] = v
	}
	return env, file
}

func (o LocateOptions) fromContainer(c *container) (*Source, error) {
	env, file := o.containerEnvWithFile(c)
	mounts := c.Mounts
	if o.Dir != "" {
		mounts = append([]mount{{Source: o.Dir, Destination: "/pds"}}, mounts...)
	}
	workingDir := c.WorkingDir
	if workingDir == "" {
		workingDir = "/app"
	}
	s, err := newSource(env, mountMapper(mounts), workingDir)
	if err != nil {
		return nil, fmt.Errorf("container %s: %w", c.Name, err)
	}
	s.Runtime = &containerRuntime{docker: o.Docker, name: c.Name, image: c.Image, workingDir: c.WorkingDir}
	s.Found = []string{fmt.Sprintf("Container %s (%s)", c.Name, c.Image)}
	if file != "" {
		s.Found = append(s.Found, "Configuration from the container's environment and "+file)
	} else {
		s.Found = append(s.Found, "Configuration from the container's environment")
	}
	return s, nil
}

// process is a PDS process found on this machine.
type process struct {
	pid      int
	env      map[string]string
	cwd, exe string
	unit     string
	// userUnit says unit is a systemd user service of this user.
	userUnit bool
}

// processes finds every process outside a container whose environment has
// PDS_HOSTNAME. It also reports whether some processes could not be read.
func (o LocateOptions) processes() ([]process, bool) {
	entries, err := os.ReadDir(o.procRoot)
	if err != nil {
		return nil, false
	}
	var found []process
	unreadable := false
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join(o.procRoot, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "environ"))
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				unreadable = true
			}
			continue
		}
		if !strings.Contains(string(raw), "PDS_HOSTNAME=") {
			continue
		}
		cgroup, _ := os.ReadFile(filepath.Join(dir, "cgroup"))
		if inContainer(string(cgroup)) {
			continue
		}
		env := map[string]string{}
		for _, pair := range strings.Split(string(raw), "\x00") {
			if k, v, ok := strings.Cut(pair, "="); ok {
				env[k] = v
			}
		}
		p := process{pid: pid, env: env}
		p.unit, p.userUnit = unitOf(string(cgroup))
		if p.userUnit && ownerOf(dir) != os.Getuid() {
			p.unit, p.userUnit = "", false
		}
		p.cwd, _ = os.Readlink(filepath.Join(dir, "cwd"))
		p.exe, _ = os.Readlink(filepath.Join(dir, "exe"))
		found = append(found, p)
	}
	return found, unreadable
}

// inContainer reports whether a process's cgroup belongs to a container.
func inContainer(cgroup string) bool {
	for _, marker := range []string{"docker", "containerd", "kubepods", "libpod", "lxc"} {
		if strings.Contains(cgroup, marker) {
			return true
		}
	}
	return false
}

// unitOf is the systemd service a process's cgroup belongs to, and whether
// it is a user service.
func unitOf(cgroup string) (string, bool) {
	for _, line := range strings.Split(cgroup, "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		base := path.Base(parts[2])
		if strings.HasSuffix(base, ".service") && !strings.HasPrefix(base, "user@") {
			return base, strings.Contains(parts[2], "/user@")
		}
	}
	return "", false
}

// processCandidates groups PDS processes by hostname, since a wrapper such
// as pnpm and the PDS it starts share one environment. The newest process
// stands for the group.
func (o LocateOptions) processCandidates() ([]candidate, bool) {
	found, unreadable := o.processes()
	byHost := map[string]process{}
	for _, p := range found {
		h := hostnameOf(p.env)
		if prev, ok := byHost[h]; !ok || p.pid > prev.pid {
			byHost[h] = p
		}
	}
	hosts := make([]string, 0, len(byHost))
	for h := range byHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	var cands []candidate
	for _, h := range hosts {
		p := byHost[h]
		label := fmt.Sprintf("process %d", p.pid)
		switch {
		case p.unit != "" && p.userUnit:
			label = "systemd user unit " + p.unit
		case p.unit != "":
			label = "systemd unit " + p.unit
		}
		cands = append(cands, candidate{label: label, hostname: h, running: true, open: func() (*Source, error) { return o.fromProcess(p, "") }})
	}
	return cands, unreadable
}

func (o LocateOptions) fromProcess(p process, envFile string) (*Source, error) {
	env := map[string]string{}
	if envFile != "" {
		raw, err := os.ReadFile(envFile)
		if err != nil {
			return nil, err
		}
		env = ParseEnv(string(raw))
	}
	for k, v := range p.env {
		env[k] = v
	}
	s, err := newSource(env, sameMachine, p.cwd)
	if err != nil {
		return nil, err
	}
	r := o.processRuntime(s.Port)
	r.pid = p.pid
	if r.unit == "" {
		r.unit, r.userUnit = p.unit, p.userUnit
	}
	r.appDir = p.cwd
	if strings.Contains(filepath.Base(p.exe), "node") {
		r.node = p.exe
	}
	s.Runtime = r
	s.Found = []string{fmt.Sprintf("A PDS outside Docker, %s, in %s", r.Describe(), p.cwd), "Configuration from the process's environment"}
	if envFile != "" {
		s.Found[1] += " and " + envFile
	}
	return s, nil
}

func (o LocateOptions) processRuntime(port int) *processRuntime {
	r := &processRuntime{
		port:         port,
		unit:         o.Service,
		stopCommand:  o.StopCommand,
		startCommand: o.StartCommand,
		in:           o.In,
		out:          o.Out,
		interactive:  o.Interactive,
		http:         o.HTTP,
		wait:         10 * time.Minute,
	}
	if node, err := lookNode(); err == nil {
		r.node = node
	}
	return r
}

// fromService is the PDS process the systemd unit named by --service runs.
func (o LocateOptions) fromService() (*Source, error) {
	unit := o.Service
	if !strings.Contains(unit, ".") {
		unit += ".service"
	}
	procs, unreadable := o.processes()
	var match *process
	for i := range procs {
		if procs[i].unit == unit && (match == nil || procs[i].pid > match.pid) {
			match = &procs[i]
		}
	}
	if match == nil {
		why := ""
		if unreadable {
			why = " Some processes could not be read. Run protobase-move as root."
		}
		return nil, fmt.Errorf("no running PDS was found in %s.%s Pass --env with its configuration file when it is stopped", unit, why)
	}
	o.Service = ""
	s, err := o.fromProcess(*match, "")
	if err != nil {
		return nil, err
	}
	return s, nil
}

// fromEnvFile is a PDS outside Docker, given by its configuration file. A
// running process with the same hostname supplies its working directory and
// systemd unit.
func (o LocateOptions) fromEnvFile(file string) (*Source, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("the configuration file could not be read: %w", err)
	}
	env := ParseEnv(string(raw))
	host := hostnameOf(env)
	procs, _ := o.processes()
	var match *process
	for i := range procs {
		if hostnameOf(procs[i].env) == host && (match == nil || procs[i].pid > match.pid) {
			match = &procs[i]
		}
	}
	if match != nil {
		return o.fromProcess(*match, file)
	}

	s, err := newSource(env, sameMachine, filepath.Dir(file))
	if err != nil {
		return nil, err
	}
	r := o.processRuntime(s.Port)
	r.appDir = filepath.Dir(file)
	s.Runtime = r
	s.Found = []string{"A PDS outside Docker, " + r.Describe(), "Configuration from " + file}
	return s, nil
}

// envFileCandidates are configuration files in the usual places, for a PDS
// outside Docker that is not running.
func (o LocateOptions) envFileCandidates() []candidate {
	var cands []candidate
	for _, file := range o.envFiles {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		env := ParseEnv(string(raw))
		if env["PDS_HOSTNAME"] == "" {
			continue
		}
		file := file
		cands = append(cands, candidate{label: "configuration file " + file, hostname: hostnameOf(env), open: func() (*Source, error) { return o.fromEnvFile(file) }})
	}
	return cands
}

func lookNode() (string, error) {
	for _, name := range []string{"node", "nodejs"} {
		if p, err := execLookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("node was not found")
}
