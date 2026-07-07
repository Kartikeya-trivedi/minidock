// Package cli is the `minidock` client. It parses command-line arguments and
// talks to the daemon (minidockd) over the HTTP API in internal/api. It holds
// almost no logic of its own — the engine lives in the daemon.
package cli

import (
	"fmt"
	"os"
)

const usage = `minidock — a tiny container engine you can read in an afternoon.

USAGE:
    minidock <command> [arguments]

The minidock client talks to the minidockd daemon. Start the daemon first
(Linux/WSL2):   sudo minidockd

COMMANDS:
  Containers:
    run        Create + start a container (use -d to detach)
    ps         List containers
    start      Start a created/stopped container
    stop       Stop a running container (SIGTERM, then SIGKILL)
    kill       Send a signal to a running container
    logs       Show a container's output (use -f to follow)
    exec       Run a command inside a running container
    inspect    Show a container's full configuration
    rm         Remove one or more (stopped) containers

  Images:
    images     List images
    import     Import a rootfs tarball as an image (minidock's "pull")
    build      Build an image from a Minifile
    rmi        Remove one or more images

  Other:
    version    Show client and daemon versions
    help       Show this help

EXAMPLES:
    sudo minidockd &                                  # start the daemon
    minidock import alpine-minirootfs.tar.gz alpine:latest
    minidock run -d --name web --memory 64m alpine:latest /bin/sh -c 'while true; do sleep 1; done'
    minidock ps
    minidock logs -f web
    minidock exec web ps -ef
    minidock stop web`

// Main is the client entry point.
func Main(args []string) error {
	if len(args) == 0 {
		fmt.Println(usage)
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "run":
		return cmdRun(rest)
	case "ps":
		return cmdPS(rest)
	case "start":
		return cmdStart(rest)
	case "stop":
		return cmdStop(rest)
	case "kill":
		return cmdKill(rest)
	case "logs":
		return cmdLogs(rest)
	case "exec":
		return cmdExec(rest)
	case "inspect":
		return cmdInspect(rest)
	case "rm":
		return cmdRM(rest)
	case "images":
		return cmdImages(rest)
	case "import":
		return cmdImport(rest)
	case "build":
		return cmdBuild(rest)
	case "rmi":
		return cmdRMI(rest)
	case "version", "--version", "-v":
		return cmdVersion(rest)
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	default:
		fmt.Fprintln(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", cmd)
	}
}
