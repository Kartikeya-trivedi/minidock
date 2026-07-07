// Command minidock is the client CLI. It parses your command and sends it to
// the minidockd daemon over the HTTP API (a unix socket on Linux, TCP elsewhere).
//
// Unlike the daemon, the client never spawns containers itself, so it does not
// need the "__child" re-exec hook — that lives in cmd/minidockd.
package main

import (
	"fmt"
	"os"

	"minidock/internal/cli"
)

func main() {
	if err := cli.Main(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "minidock:", err)
		os.Exit(1)
	}
}
