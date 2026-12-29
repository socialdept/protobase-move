package move

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Docker runs docker commands on this machine.
type Docker interface {
	Run(ctx context.Context, args ...string) (string, error)
}

// CLI is Docker through the docker binary.
type CLI struct{ Binary string }

// errNoDocker is returned when the docker binary is not installed.
var errNoDocker = errors.New("docker is not installed")

func (c CLI) Run(ctx context.Context, args ...string) (string, error) {
	binary := c.Binary
	if binary == "" {
		binary = "docker"
	}
	if _, err := exec.LookPath(binary); err != nil {
		return "", errNoDocker
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %s", args[0], strings.TrimSpace(stderr.String()+" "+err.Error()))
	}
	return stdout.String(), nil
}

// container is what docker inspect says about a container.
type container struct {
	Name       string
	Image      string
	Env        map[string]string
	WorkingDir string
	Mounts     []mount
	Running    bool
}

type mount struct {
	Source      string
	Destination string
}

type inspected struct {
	Name   string
	Config struct {
		Image      string
		Env        []string
		WorkingDir string
	}
	Mounts []mount
	State  struct{ Running bool }
}

func (raw inspected) container() *container {
	c := &container{
		Name:       strings.TrimPrefix(raw.Name, "/"),
		Image:      raw.Config.Image,
		Env:        map[string]string{},
		WorkingDir: raw.Config.WorkingDir,
		Mounts:     raw.Mounts,
		Running:    raw.State.Running,
	}
	for _, pair := range raw.Config.Env {
		if key, value, ok := strings.Cut(pair, "="); ok {
			c.Env[key] = value
		}
	}
	return c
}

// inspect reads one or more containers by name or ID.
func inspect(ctx context.Context, docker Docker, names ...string) ([]*container, error) {
	out, err := docker.Run(ctx, append([]string{"container", "inspect"}, names...)...)
	if err != nil {
		return nil, err
	}
	var raw []inspected
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	found := make([]*container, 0, len(raw))
	for _, r := range raw {
		found = append(found, r.container())
	}
	return found, nil
}

// allContainers reads every container on this machine, running or stopped.
func allContainers(ctx context.Context, docker Docker) ([]*container, error) {
	out, err := docker.Run(ctx, "ps", "--all", "--quiet", "--no-trunc")
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(out)
	if len(ids) == 0 {
		return nil, nil
	}
	return inspect(ctx, docker, ids...)
}

// containerRuntime runs the PDS in a Docker container.
type containerRuntime struct {
	docker     Docker
	name       string
	image      string
	workingDir string
}

func (r *containerRuntime) Describe() string { return "container " + r.name }

func (r *containerRuntime) Running(ctx context.Context) (bool, error) {
	found, err := inspect(ctx, r.docker, r.name)
	if err != nil {
		return false, err
	}
	return len(found) == 1 && found[0].Running, nil
}

func (r *containerRuntime) Stop(ctx context.Context) error {
	_, err := r.docker.Run(ctx, "stop", "--time", "30", r.name)
	return err
}

func (r *containerRuntime) Start(ctx context.Context) error {
	_, err := r.docker.Run(ctx, "start", r.name)
	return err
}

func (r *containerRuntime) dir() string {
	if r.workingDir != "" {
		return r.workingDir
	}
	return "/app"
}

func (r *containerRuntime) Status(ctx context.Context, _ *Source) (Status, error) {
	output, err := r.docker.Run(ctx, "exec", "-w", r.dir(), r.name, "node", "-e", statusScript)
	if err != nil {
		return Status{}, fmt.Errorf("the PDS could not be asked for its repos: %w", err)
	}
	var status Status
	return status, result(output, &status)
}

// Snapshot copies the databases through the running container, or through
// a throwaway one from its image, with its volumes and no network, when it
// is stopped.
func (r *containerRuntime) Snapshot(ctx context.Context, _ *Source, jobsFile, target string) ([]Snapshot, error) {
	running, err := r.Running(ctx)
	if err != nil {
		return nil, err
	}
	var output string
	if running {
		output, err = r.docker.Run(ctx, "exec", "-w", r.dir(), r.name, "node", "-e", snapshotScript, jobsFile, target)
	} else {
		output, err = r.docker.Run(ctx, "run", "--rm", "--network", "none", "--volumes-from", r.name,
			"-w", r.dir(), "--entrypoint", "node", r.image, "-e", snapshotScript, jobsFile, target)
	}
	if err != nil {
		return nil, err
	}
	var snapshots []Snapshot
	return snapshots, result(output, &snapshots)
}
