// Command sc is the Swarm Cannon CLI/TUI entry point.
package main

import (
	"os"

	"github.com/otwarteklatki/swarm-cannon/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
