// Command ctx-eval is the standalone evaluation CLI for recording, replaying,
// and diffing deterministic ctx-builder evaluation snapshots.
package main

import (
	"fmt"
	"os"

	"softwares.drimotta.dev/ctx-builder/internal/eval"
)

func main() {
	cmd := eval.NewRootCmd(eval.CLIDeps{})
	if err := cmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
