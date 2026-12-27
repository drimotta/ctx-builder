// Command ctx-builder is the thin CLI entrypoint for assembling token-budgeted
// coding context bundles from natural-language work items.
package main

import (
	"fmt"
	"os"

	"softwares.drimotta.dev/ctx-builder/internal/cli"
)

func main() {
	cmd := cli.NewRootCmd(cli.Dependencies{})
	if err := cmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
