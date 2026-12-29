# protobase-move

`protobase-move` moves a Bluesky reference PDS running in Docker into [Protobase](https://protobase.at). The hostname, accounts, signing keys and blobs move with it, so accounts keep their identities and their sessions.

It runs on the server that hosts the PDS today. Linux only, amd64 or arm64, with no dependencies beyond Docker.

## Installing

```sh
curl -fsSL https://github.com/socialdept/protobase-move/releases/latest/download/install.sh | sh
```

The installer checks the download against the release's `SHA256SUMS` and puts the binary in `/usr/local/bin`. `PROTOBASE_MOVE_VERSION` picks a release (`v0.1.0`) and `PROTOBASE_MOVE_DIR` the directory it goes in. Each release also carries a build provenance attestation, which `gh attestation verify protobase-move-linux-amd64 --repo socialdept/protobase-move` checks.

## Moving a server

Start the move from the server's page on Protobase, which shows the import token. Then, on the PDS's server, as a user that can run `docker` and read the PDS's directory (usually root):

```sh
protobase-move connect     # asks for the token, reports the server, copies nothing
protobase-move precopy     # copies blobs and databases while the PDS runs, as often as needed
protobase-move cutover     # stops the PDS, sends what changed and hands it over
protobase-move rollback    # within the first hour, starts the old PDS again
protobase-move status      # shows the import and its progress
```

`precopy` can run as many times as you like. Each run sends only what changed since the last, so the final `cutover` is short. Progress shows on the server's page on Protobase while each run goes.

`cutover` stops nothing until the hostname's `_protobase` TXT record checks out, and prints the record when it is missing. Once the import finishes it prints the DNS records the hostname needs. If the import fails, the old PDS starts again.

`rollback` works for an hour after a finished import. Writes made on Protobase in that time are not carried back.

## Options

| Option | Default | What it sets |
|---|---|---|
| `--container` | `pds` | The PDS container's name |
| `--dir` | | The directory holding `pds.env`, when the container mounts none at `/pds` |
| `--token-file` | | A file holding the import token |
| `--yes` | | Cut over without asking |
| `--docker` | `docker` | The docker binary |
| `--api` | `https://protobase.at` | Protobase's address, also `PROTOBASE_MOVE_API` |

`connect` saves the token per hostname in `~/.config/protobase-move/tokens.json` (mode 600). `PROTOBASE_MOVE_TOKEN` or `--token-file` take its place in scripts. A token given as an argument shows in the process list and the shell's history, so paste it when asked or pipe it in.

## What it reads and sends

- **Blobs**, from the PDS's disk or from its S3 blob store, each checked against its CID on arrival.
- **Databases**, copied with the PDS image's own SQLite while the PDS runs. Snapshots and the record of uploaded blobs are kept in `.protobase-move` inside the PDS's data directory.
- **`pds.env`**, sealed to a key only Protobase holds before it leaves the server. Only the values Protobase reads are sent.

## Building

```sh
go test ./...
scripts/build.sh v0.1.0    # builds both architectures into dist/v0.1.0
```

`scripts/release.sh v0.1.0 --execute` tags `main` and pushes the tag, and the release workflow tests, builds, attests and publishes it.

## License

[FSL-1.1-ALv2](LICENSE.md). Each version becomes Apache 2.0 two years after its release.
