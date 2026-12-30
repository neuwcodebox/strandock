package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

const rootHelp = `Strandock: run AI agent threads on your own machines.

Usage: strandock <command> [options]

Commands:
  server    Start the coordination server
  worker    Register, inspect, configure or run a worker
  admin     Manage worker registration, notifications and approvals
  thread    Start, monitor, resume or control a thread; retrieve files
  release   Create signing keys or signed release metadata
  version   Print the executable version

Run strandock <command> --help for commands, options and examples.
`

const workerHelp = `Manage a worker on this machine.

Usage: strandock worker <command> [options]

Commands:
  register            Register with a one-time code
  doctor              Check server reachability and provider readiness
  login               Sign in to a private Codex home and configure it
  start               Run the supervised worker in the foreground
  configure worker    Set worker metadata, capacity or retention
  configure provider  Set provider binary, model defaults or private Codex home
  service install     Install and start the user autostart service
  service restart     Restart after active work finishes
  service status      Check the autostart service status
  service uninstall   Uninstall the autostart service
  pin                 Preserve or unpin a thread's local workspace
  run                 Run the internal worker process (normally use start)

Examples:
  strandock worker register --server https://strandock.example.com --name home-pc --description "Development PC" --service
  strandock worker doctor
  strandock worker login
  strandock worker configure worker --slots 16
  strandock worker service status

Run strandock worker <command> --help for options.
`

const adminHelp = `Operate the Strandock server.

Usage: strandock admin <command> [options]

Commands:
  code          Issue a 15-minute one-time worker registration code
  mcp-code      Issue a 15-minute one-time OAuth MCP connection code
  revoke        Revoke a worker's credentials
  hook          Register or update a notification webhook
  deliveries    Inspect notification delivery status
  approve       Respond to a pending provider approval

Authentication: STRANDOCK_ADMIN_TOKEN (or STRANDOCK_TOKEN with admin rights).
Server address: STRANDOCK_SERVER or --server.

Examples:
  strandock admin code --server https://strandock.example.com
  strandock admin deliveries --thread-id THREAD_ID

Run strandock admin <command> --help for options.
`

const threadHelp = `Use Strandock threads.

Usage: strandock thread <command> [options]

Commands:
  workers       List workers, availability and provider models
  list          List or search threads
  start         Start a new thread
  read          Inspect status, result, questions and event history
  wait          Wait for the result or a pending question
  resume        Continue an existing thread
  steer         Add instructions to the active turn
  interrupt     Interrupt an execution or a turn
  answer        Answer a pending provider question
  request-file  Request a file or ZIP folder from an inactive thread
  read-file     Read or save a requested file

Authentication: STRANDOCK_TOKEN. Server address: STRANDOCK_SERVER or --server.

Examples:
  strandock thread workers
  strandock thread start --worker WORKER_ID --prompt "Run tests"
  strandock thread read --id THREAD_ID
  strandock thread wait --id THREAD_ID
  strandock thread resume --id THREAD_ID --prompt "Fix failures"

Run strandock thread <command> --help for options. Use --json for the raw API response.
`

const releaseHelp = `Release signing tools.

Usage: strandock release <command> [options]

Commands:
  keygen      Generate an Ed25519 signing key pair
  public-key  Derive the public key from STRANDOCK_SIGNING_KEY
  manifest    Sign metadata for one release binary

Keep the private key secret. Only the public key belongs on workers.
Run strandock release <command> --help for options.
`

func isHelp(arg string) bool {
	return arg == "help" || arg == "--help" || arg == "-help" || arg == "-h" || arg == "--h"
}

func groupHelp(args []string, help string) bool {
	if len(args) == 0 || (len(args) == 1 && isHelp(args[0])) {
		fmt.Fprint(os.Stdout, help)
		return true
	}
	return false
}

func unknownCommand(group, op string) error {
	return fmt.Errorf("unknown command %q; run strandock%s --help", op, group)
}

func newFlags(name string) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Usage = func() {}
	return f
}

// Parse without starting work on help or malformed invocations. Explicit help
// is printed to stdout, while actual errors are returned to main for stderr.
func parseFlags(f *flag.FlagSet, args []string, summary, example string) error {
	if err := f.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprintf(os.Stdout, "%s\n\nUsage: strandock %s", summary, f.Name())
			hasFlags := false
			f.VisitAll(func(*flag.Flag) { hasFlags = true })
			if hasFlags {
				fmt.Fprintln(os.Stdout, " [options]\n\nOptions:")
				f.SetOutput(os.Stdout)
				f.PrintDefaults()
				f.SetOutput(io.Discard)
			} else {
				fmt.Fprintln(os.Stdout)
			}
			if example != "" {
				fmt.Fprintf(os.Stdout, "\nExample:\n  strandock %s\n", example)
			}
			return err
		}
		return fmt.Errorf("%w; run strandock %s --help", err, f.Name())
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q; run strandock %s --help", f.Arg(0), f.Name())
	}
	return nil
}
