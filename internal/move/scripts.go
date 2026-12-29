package move

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const resultMarker = "__PROTOBASE_MOVE__"

// prelude finds the image's better-sqlite3, the driver the PDS itself uses,
// since the image ships no sqlite3 binary. pnpm keeps the real copy under
// .pnpm, so several places are tried.
const prelude = `
let Database = null;
for (const candidate of ['better-sqlite3', '/app/node_modules/.pnpm/node_modules/better-sqlite3']) {
  try { Database = require(candidate); break; } catch (e) {}
}
const out = (value) => console.log('` + resultMarker + `' + JSON.stringify(value));
`

// snapshotScript copies every database in the data directory (argv[1]) into
// argv[2] with VACUUM INTO, which reads one consistent state while the PDS
// keeps writing, then checks each copy. Actor keys are copied as they are.
const snapshotScript = prelude + `
if (!Database) { throw new Error('better-sqlite3 was not found in the PDS image'); }
const fs = require('fs'), path = require('path');
const [data, target] = [process.argv[1], process.argv[2]];
const files = [];
for (const name of ['account.sqlite', 'sequencer.sqlite', 'did_cache.sqlite']) {
  if (fs.existsSync(path.join(data, name))) files.push(name);
}
const actors = path.join(data, 'actors');
if (fs.existsSync(actors)) {
  for (const shard of fs.readdirSync(actors)) {
    const shardDir = path.join(actors, shard);
    if (!fs.statSync(shardDir).isDirectory()) continue;
    for (const did of fs.readdirSync(shardDir)) {
      const didDir = path.join(shardDir, did);
      if (!fs.statSync(didDir).isDirectory()) continue;
      for (const name of ['store.sqlite', 'key']) {
        if (fs.existsSync(path.join(didDir, name))) files.push(['actors', shard, did, name].join('/'));
      }
    }
  }
}
fs.rmSync(target, { recursive: true, force: true });
const results = [];
for (const file of files) {
  const from = path.join(data, file), to = path.join(target, file);
  fs.mkdirSync(path.dirname(to), { recursive: true });
  if (!file.endsWith('.sqlite')) {
    fs.copyFileSync(from, to);
    results.push({ path: file, check: 'ok' });
    continue;
  }
  const db = new Database(from, { readonly: true, fileMustExist: true });
  db.pragma('busy_timeout = 30000');
  db.prepare('VACUUM INTO ?').run(to);
  db.close();
  const copy = new Database(to, { readonly: true });
  const check = copy.pragma('integrity_check', { simple: true });
  copy.close();
  results.push({ path: file, check });
}
out(results);
`

// statusScript asks the running PDS for its version and counts its repos.
const statusScript = prelude + `
const base = 'http://127.0.0.1:' + (process.env.PDS_PORT || 3000) + '/xrpc/';
(async () => {
  const health = await (await fetch(base + '_health')).json();
  let repos = 0, cursor;
  do {
    const url = new URL(base + 'com.atproto.sync.listRepos');
    url.searchParams.set('limit', '1000');
    if (cursor) url.searchParams.set('cursor', cursor);
    const res = await fetch(url);
    if (!res.ok) throw new Error('listRepos answered ' + res.status);
    const page = await res.json();
    const count = (page.repos || []).length;
    repos += count;
    cursor = count > 0 ? page.cursor : undefined;
  } while (cursor);
  out({ version: health.version, repos });
})().catch((e) => { console.error(e.message); process.exit(1); });
`

// Snapshot is one copied file and its integrity check.
type Snapshot struct {
	Path  string `json:"path"`
	Check string `json:"check"`
}

// Status is what the running PDS reports.
type Status struct {
	Version string `json:"version"`
	Repos   int    `json:"repos"`
}

// Snapshots copies the databases into the work directory, through the
// running container, or a throwaway one from its image when it is stopped.
func (s *Source) Snapshots(ctx context.Context, docker Docker) ([]Snapshot, error) {
	running, err := s.isRunning(ctx, docker)
	if err != nil {
		return nil, err
	}
	var output string
	target := s.WorkDir() + "/snapshot"
	if running {
		output, err = docker.Run(ctx, "exec", "-w", "/app", s.Container, "node", "-e", snapshotScript, s.DataDir, target)
	} else {
		output, err = docker.Run(ctx, "run", "--rm", "--network", "none", "--volumes-from", s.Container,
			"-w", "/app", "--entrypoint", "node", s.Image, "-e", snapshotScript, s.DataDir, target)
	}
	if err != nil {
		return nil, fmt.Errorf("the databases could not be copied: %w", err)
	}
	var snapshots []Snapshot
	if err := result(output, &snapshots); err != nil {
		return nil, err
	}
	for _, snap := range snapshots {
		if snap.Check != "ok" {
			return nil, fmt.Errorf("the copy of %s failed its integrity check: %s", snap.Path, snap.Check)
		}
	}
	return snapshots, nil
}

// Status asks the running PDS for its version and repo count.
func (s *Source) Status(ctx context.Context, docker Docker) (Status, error) {
	output, err := docker.Run(ctx, "exec", "-w", "/app", s.Container, "node", "-e", statusScript)
	if err != nil {
		return Status{}, fmt.Errorf("the PDS could not be asked for its repos: %w", err)
	}
	var status Status
	return status, result(output, &status)
}

func (s *Source) isRunning(ctx context.Context, docker Docker) (bool, error) {
	c, err := inspect(ctx, docker, s.Container)
	if err != nil {
		return false, err
	}
	return c.State.Running, nil
}

func result(output string, into any) error {
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(line, resultMarker); ok {
			return json.Unmarshal([]byte(rest), into)
		}
	}
	return errors.New("the script gave no result")
}
