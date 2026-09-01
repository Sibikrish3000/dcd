// Command dcd diagnoses why a Docker build did not use its cache.
//
// `dcd build` wraps docker buildx build and records what it observed;
// `dcd record` does the same walk and parse without invoking Docker at all.
// `dcd export` / `dcd import` move a series between machines — the pair that
// keeps dcd from being permanently in first-run mode on ephemeral CI runners.
package main

import (
	"fmt"
	"os"

	"github.com/sibikrish3000/dcd/internal/cli"
)

func main() {
	err := cli.Root().Execute()
	// dcd build is a transparent wrapper: when the error is a propagated
	// buildx exit code, the build already explained itself on the user's own
	// terminal, and printing "dcd: build exited with status 1" on top of that
	// is noise, not information.
	if err != nil && !cli.IsBuildExit(err) {
		fmt.Fprintln(os.Stderr, "dcd:", err)
	}
	os.Exit(cli.ExitCode(err))
}
