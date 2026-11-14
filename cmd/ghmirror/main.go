// Command ghmirror is a read-only GitHub mirror. See docs/spec.md.
package main

import (
	"fmt"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/version"
)

func main() {
	// Git re-executes this binary as its askpass helper; that call answers
	// the prompt and exits here, before anything else starts.
	gitx.AskpassMain()

	fmt.Println("ghmirror", version.String())
}
