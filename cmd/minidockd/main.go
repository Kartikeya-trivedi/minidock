// Command minidockd is the minidock daemon (engine). It owns images and
// containers and serves the HTTP API that the `minidock` CLI talks to.
//
// Like the single-binary version before it, it also handles the hidden
// "__child" re-exec argument: when the daemon starts a container it runs
// /proc/self/exe (i.e. THIS binary) again with "__child" inside fresh
// namespaces. That branch must be handled before anything else.
package main

import (
	"fmt"
	"os"

	"minidock/internal/container"
	"minidock/internal/daemon"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "__child" {
		container.Child()
		return
	}

	d, err := daemon.New()
	if err != nil {
		fmt.Fprintln(os.Stderr, "minidockd:", err)
		os.Exit(1)
	}
	if err := d.Serve(); err != nil {
		fmt.Fprintln(os.Stderr, "minidockd:", err)
		os.Exit(1)
	}
}
