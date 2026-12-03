// Command ux-fixture-serve is the serve command of the UX steward's fixture
// target (testdata/ux-fixture): a static file server that keeps the serve
// contract. It listens on 127.0.0.1:$SC_UX_PORT, serves the directory it
// was started in (the worktree sc is serving), stays in the foreground and
// exits on SIGTERM.
//
// Build it once and name the binary as the fixture's serve command:
//
//	go build -o bin/ux-fixture-serve ./scripts/demo/uxfixture
//
//	[steward]
//	serve_command = "/absolute/path/to/bin/ux-fixture-serve"
//	flows = ["../flows.md"]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/otwarteklatki/swarm-cannon/internal/testutil/uxfixture"
)

func main() {
	dir := flag.String("dir", ".", "the directory to serve")
	flag.Parse()
	addr, err := uxfixture.Addr()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ux-fixture-serve:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = uxfixture.Serve(ctx, addr, *dir, func(base string) {
		fmt.Printf("ux-fixture-serve: serving %s at %s\n", *dir, base)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ux-fixture-serve:", err)
		os.Exit(1)
	}
}
