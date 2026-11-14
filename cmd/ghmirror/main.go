// Command ghmirror is a read-only GitHub mirror. See docs/spec.md.
package main

import (
	"os"

	"github.com/justin13888/ghmirror/internal/cli"
	"github.com/justin13888/ghmirror/internal/gitx"
)

func main() {
	// Git re-executes this binary as its askpass helper; that call answers
	// the prompt and exits here, before anything else starts.
	gitx.AskpassMain()

	os.Exit(cli.Main(os.Args, os.Stdin, os.Stdout, os.Stderr, os.Environ()))
}
