package move

import (
	"bytes"
	"context"
	"encoding/json"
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

func (c CLI) Run(ctx context.Context, args ...string) (string, error) {
	binary := c.Binary
	if binary == "" {
		binary = "docker"
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %s", args[0], strings.TrimSpace(stderr.String()+" "+err.Error()))
	}
	return stdout.String(), nil
}

// container is what docker inspect says about the PDS container.
type container struct {
	Image  string
	Mounts []mount
	State  struct{ Running bool }
}

type mount struct {
	Source      string
	Destination string
}

func inspect(ctx context.Context, docker Docker, name string) (*container, error) {
	out, err := docker.Run(ctx, "container", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Config struct{ Image string }
		Mounts []mount
		State  struct{ Running bool }
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	return &container{Image: raw.Config.Image, Mounts: raw.Mounts, State: raw.State}, nil
}
