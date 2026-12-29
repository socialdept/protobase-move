# protobase-move

`protobase-move` moves a Bluesky reference PDS into [Protobase](https://protobase.at). The hostname, accounts, signing keys and blobs move with it, so accounts keep their identities and their sessions.

It runs on the server that hosts the PDS today. Linux only, amd64 or arm64. The PDS can run in Docker, or outside it under systemd or another supervisor.

## Installing

```sh
curl -fsSL https://github.com/socialdept/protobase-move/releases/latest/download/install.sh | sh
```

The installer checks the download against the release's `SHA256SUMS` and puts the binary in `/usr/local/bin`. `PROTOBASE_MOVE_VERSION` picks a release (`v0.1.0`) and `PROTOBASE_MOVE_DIR` the directory it goes in. Each release also carries a build provenance attestation, which `gh attestation verify protobase-move-linux-amd64 --repo socialdept/protobase-move` checks.

## Moving a server

Start the move from the server's page on Protobase, which shows the import token. Then, on the PDS's server, as root or a user that can run `docker` and read the PDS's directory:

```sh
protobase-move find        # shows the PDS it found and where its data is
protobase-move check       # copies the databases here and checks them, sends nothing
protobase-move connect     # asks for the token, reports the server, copies nothing
protobase-move precopy     # copies blobs and databases while the PDS runs, as often as needed
protobase-move cutover     # stops the PDS, sends what changed and hands it over
protobase-move rollback    # within the first hour, starts the old PDS again
protobase-move status      # shows the import and its progress
```

`precopy` can run as many times as you like. Each run sends only what changed since the last, so the final `cutover` is short. Progress shows on the server's page on Protobase while each run goes.

`cutover` stops nothing until the hostname's `_protobase` TXT record checks out, and prints the record when it is missing. Once the import finishes it prints the DNS records the hostname needs. If the import fails, the old PDS starts again.

`rollback` works for an hour after a finished import. Writes made on Protobase in that time are not carried back.

## Finding the PDS

`protobase-move` looks for the PDS by itself, in this order:

1. A Docker container running the reference PDS, by its image or a `PDS_HOSTNAME` in its environment, running or stopped. Its name does not matter. Other PDS implementations are left out.
2. A PDS process outside Docker, by `PDS_HOSTNAME` in its environment, with its systemd unit when it has one.
3. A stopped PDS's configuration in `/pds/pds.env`, `/opt/pds`, `/etc/pds`, `/srv/pds` or `/var/lib/pds`.

The configuration comes from the container's or the process's environment, filled in from a `pds.env` the container mounts at `/pds`. The databases, actor stores and blobs are found the way the PDS finds them, with `PDS_DATA_DIRECTORY`, `PDS_ACCOUNT_DB_LOCATION`, `PDS_ACTOR_STORE_DIRECTORY` and the other location settings, and relative paths from its working directory. A container's data must be on a volume or bind mount.

When it finds several, it takes the one connected before or the only one running and says so. Otherwise it asks which one, and when it finds none it asks for the container's name or the configuration file. Run without a terminal, it lists what it found and stops. `--container`, `--service` or `--env` name the PDS directly.

A PDS outside Docker is stopped and started with `systemctl` when it runs under systemd. Otherwise `--stop-command` and `--start-command` give the commands, or `cutover` asks for it to be stopped by hand and waits until it no longer answers. Its databases are copied with `sqlite3` 3.27 or later, or with the PDS's own driver when there is none.

## Options

| Option | Default | What it sets |
|---|---|---|
| `--container` | | The PDS container's name |
| `--env` | | The configuration file of a PDS outside Docker |
| `--service` | | The systemd unit of a PDS outside Docker |
| `--stop-command`, `--start-command` | | Shell commands that stop and start a PDS outside Docker without systemd |
| `--dir` | | The directory holding the container's `pds.env`, when it is not mounted at `/pds` |
| `--token-file` | | A file holding the import token |
| `--yes` | | Cut over without asking |
| `--docker` | `docker` | The docker binary |
| `--api` | `https://protobase.at` | Protobase's address, also `PROTOBASE_MOVE_API` |

`connect` saves the token per hostname in `~/.config/protobase-move/tokens.json` (mode 600). `PROTOBASE_MOVE_TOKEN` or `--token-file` take its place in scripts. A token given as an argument shows in the process list and the shell's history, so paste it when asked or pipe it in.

## What it reads and sends

- **Blobs**, from the PDS's disk or from its S3 blob store, each checked against its CID on arrival.
- **Databases**, copied while the PDS runs into one consistent snapshot each, with `VACUUM INTO`, and checked. Snapshots and the record of uploaded blobs are kept in `.protobase-move` beside the account database.
- **The PDS's configuration**, sealed to a key only Protobase holds before it leaves the server. Only the values Protobase reads are sent.

## Building

```sh
go test ./...
scripts/build.sh v0.1.0    # builds both architectures into dist/v0.1.0
```

`scripts/release.sh v0.1.0 --execute` tags `main` and pushes the tag, and the release workflow tests, builds, attests and publishes it.

## License

[FSL-1.1-ALv2](LICENSE.md). Each version becomes Apache 2.0 two years after its release.
