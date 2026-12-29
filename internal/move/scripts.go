package move

import (
	"encoding/json"
	"errors"
	"strings"
)

const resultMarker = "__PROTOBASE_MOVE__"

// prelude finds better-sqlite3, the driver the PDS itself uses, since the
// image ships no sqlite3 binary. pnpm keeps the real copy under .pnpm, so it
// is also looked up from the PDS package and from the working directory.
const prelude = `
const path = require('path');
let Database = null;
const candidates = ['better-sqlite3', path.join(process.cwd(), 'node_modules/.pnpm/node_modules/better-sqlite3'), '/app/node_modules/.pnpm/node_modules/better-sqlite3'];
try { candidates.push(require.resolve('better-sqlite3', { paths: [path.dirname(require.resolve('@atproto/pds'))] })); } catch (e) {}
for (const candidate of candidates) {
  try { Database = require(candidate); break; } catch (e) {}
}
const out = (value) => console.log('` + resultMarker + `' + JSON.stringify(value));
`

// snapshotScript copies the files listed in the jobs file (argv[1]) into
// argv[2]. Databases go through VACUUM INTO, which reads one consistent
// state while the PDS keeps writing, and each copy is checked. Actor keys
// are copied as they are.
const snapshotScript = prelude + `
if (!Database) { throw new Error('better-sqlite3 was not found next to the PDS'); }
const fs = require('fs');
const [jobsFile, target] = [process.argv[1], process.argv[2]];
const jobs = JSON.parse(fs.readFileSync(jobsFile, 'utf8'));
fs.rmSync(target, { recursive: true, force: true });
const results = [];
for (const job of jobs) {
  const to = path.join(target, job.to);
  fs.mkdirSync(path.dirname(to), { recursive: true });
  if (!job.to.endsWith('.sqlite')) {
    fs.copyFileSync(job.from, to);
    results.push({ path: job.to, check: 'ok' });
    continue;
  }
  const db = new Database(job.from, { readonly: true, fileMustExist: true });
  db.pragma('busy_timeout = 30000');
  db.prepare('VACUUM INTO ?').run(to);
  db.close();
  const copy = new Database(to, { readonly: true });
  const check = copy.pragma('integrity_check', { simple: true });
  copy.close();
  results.push({ path: job.to, check });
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

func result(output string, into any) error {
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(line, resultMarker); ok {
			return json.Unmarshal([]byte(rest), into)
		}
	}
	return errors.New("the script gave no result")
}
