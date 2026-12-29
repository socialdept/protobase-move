// protobase-move moves a Bluesky reference PDS on this machine into
// Protobase, with its hostname, accounts, sessions and blobs.
//
//	protobase-move find       show the PDS found on this machine
//	protobase-move check      copy the databases here and check them, sending nothing
//	protobase-move connect    read the token, check it and report this server, copying nothing
//	protobase-move precopy    copy blobs and databases while the PDS runs
//	protobase-move cutover    stop the PDS, send the rest and hand it over
//	protobase-move rollback   stop the copy on Protobase and start the PDS here
//	protobase-move status     show the import slot and its progress
//
// connect saves the import slot's token for this server, so the other
// commands find it. PROTOBASE_MOVE_TOKEN or --token-file override it. Run it
// as root, or as a user that can use docker and read the PDS's directory.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/socialdept/protobase-move/internal/move"
	"github.com/socialdept/protobase-move/internal/version"
)

const usage = `protobase-move moves a Bluesky reference PDS on this machine into Protobase.

Commands:
  find       Show the PDS found on this machine and where its data is.
  check      Copy the databases here and check them, and list the blobs.
             Sends nothing to Protobase.
  connect    Check the token and report this server to Protobase. Copies nothing.
             Paste the token when asked, or pipe it in. A token given as an
             argument shows in the process list and the shell's history.
  precopy    Copy blobs and databases while the PDS runs. Run it as often as needed.
  cutover    Stop the PDS, send what changed, and start it on Protobase.
  rollback   Stop the copy on Protobase and start the PDS here again.
  status     Show the import slot and its progress.
  version    Print the version.

connect saves the token for this server, so the other commands need none.
PROTOBASE_MOVE_TOKEN or --token-file take its place, for scripts.

The PDS is found by itself: a Docker container running the reference PDS, or
a PDS process on this machine, under systemd or not. When several are found,
or none, protobase-move asks. --container or --env name it directly.

Options:
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "protobase-move:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(flags(nil))
		return nil
	}
	command := args[0]
	if command == "version" {
		fmt.Println(version.Version)
		return nil
	}

	opts := &options{}
	fs := flags(opts)
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	given := ""
	if command == "connect" && fs.NArg() > 0 {
		// Flags may come after the token too.
		given = strings.TrimSpace(fs.Arg(0))
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return err
		}
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected %q", fs.Arg(0))
	}
	switch command {
	case "find", "check", "connect", "precopy", "cutover", "rollback", "status":
	default:
		printUsage(fs)
		return fmt.Errorf("unknown command %q", command)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	stdin := bufio.NewReader(os.Stdin)
	terminal := isTerminal(os.Stdin)
	client := &move.Client{API: opts.api, UploadURL: opts.uploadURL}
	mover, err := move.New(ctx, client, move.LocateOptions{
		Docker:       move.CLI{Binary: opts.docker},
		Container:    opts.container,
		Dir:          opts.dir,
		EnvFile:      opts.envFile,
		Service:      opts.service,
		StopCommand:  opts.stopCommand,
		StartCommand: opts.startCommand,
		Interactive:  terminal,
		Known:        func(hostname string) bool { return savedToken(hostname) != "" },
	}, os.Stdout, stdin)
	if err != nil {
		return err
	}
	mover.Workers = opts.workers

	switch command {
	case "find":
		mover.Describe()
		return nil
	case "check":
		mover.Describe()
		return mover.Check(ctx)
	case "connect":
		if given == "" {
			if given, err = readToken(stdin, os.Stderr, terminal); err != nil {
				return err
			}
		}
	}

	if client.Token, err = opts.token(given, mover.Source.Hostname); err != nil {
		return err
	}

	switch command {
	case "connect":
		if err := mover.Connect(ctx); err != nil {
			return err
		}
		return saveToken(mover.Source.Hostname, client.Token)
	case "precopy":
		if err := mover.Precopy(ctx); err != nil {
			if ctx.Err() != nil {
				return errors.New("stopped. What was sent is kept, and the next precopy carries on from there")
			}
			return err
		}
		return nil
	case "cutover":
		return mover.Cutover(ctx, opts.yes)
	case "rollback":
		return mover.Rollback(ctx)
	default:
		return mover.Status(ctx)
	}
}

// readToken reads the token from one line of input, asking for it when the
// input is a terminal.
func readToken(in io.Reader, prompt io.Writer, terminal bool) (string, error) {
	if terminal {
		fmt.Fprint(prompt, "Paste the token shown on the server's page: ")
	}
	reader, ok := in.(*bufio.Reader)
	if !ok {
		reader = bufio.NewReader(in)
	}
	line, err := reader.ReadString('\n')
	token := strings.TrimSpace(line)
	if token == "" {
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("the token could not be read: %w", err)
		}
		return "", errors.New("no token given. Paste the token shown on the server's page")
	}
	return token, nil
}

// isTerminal reports whether f is a terminal. /dev/null is a character
// device too, so it is ruled out by name.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

type options struct {
	api, uploadURL, tokenFile, docker string
	container, dir, envFile, service  string
	stopCommand, startCommand         string
	workers                           int
	yes                               bool
}

func flags(o *options) *flag.FlagSet {
	if o == nil {
		o = &options{}
	}
	fs := flag.NewFlagSet("protobase-move", flag.ContinueOnError)
	fs.StringVar(&o.api, "api", env("PROTOBASE_MOVE_API", "https://protobase.at"), "Protobase's address")
	fs.StringVar(&o.uploadURL, "upload-url", os.Getenv("PROTOBASE_MOVE_UPLOAD_URL"), "Where uploads go, when not the address Protobase gives")
	fs.StringVar(&o.tokenFile, "token-file", "", "A file holding the import slot's token")
	fs.StringVar(&o.container, "container", "", "The PDS container's name, when it is not found by itself")
	fs.StringVar(&o.dir, "dir", "", "The directory holding the container's pds.env, when it is not mounted at /pds")
	fs.StringVar(&o.envFile, "env", "", "The configuration file of a PDS running outside Docker")
	fs.StringVar(&o.service, "service", "", "The systemd unit of a PDS running outside Docker, when it is not found by itself")
	fs.StringVar(&o.stopCommand, "stop-command", "", "A shell command that stops a PDS running outside Docker without systemd")
	fs.StringVar(&o.startCommand, "start-command", "", "A shell command that starts it again")
	fs.StringVar(&o.docker, "docker", "docker", "The docker binary")
	fs.IntVar(&o.workers, "workers", 8, "How many blobs upload at once")
	fs.BoolVar(&o.yes, "yes", false, "Cut over without asking")
	return fs
}

// token is the one given to connect, then --token-file, then
// PROTOBASE_MOVE_TOKEN, then the one connect saved for this server.
func (o *options) token(given, hostname string) (string, error) {
	if given != "" {
		return given, nil
	}
	if o.tokenFile != "" {
		raw, err := os.ReadFile(o.tokenFile)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(raw)), nil
	}
	if token := strings.TrimSpace(os.Getenv("PROTOBASE_MOVE_TOKEN")); token != "" {
		return token, nil
	}
	if token := savedToken(hostname); token != "" {
		return token, nil
	}
	return "", fmt.Errorf("no token for %s. Run protobase-move connect with the token shown on the server's page", hostname)
}

func printUsage(fs *flag.FlagSet) {
	fmt.Fprint(os.Stderr, usage)
	fs.SetOutput(os.Stderr)
	fs.PrintDefaults()
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
