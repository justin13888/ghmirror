// Command ghmirror is a read-only GitHub mirror. See docs/spec.md.
package main

import (
	"fmt"

	"github.com/justin13888/ghmirror/internal/version"
)

func main() {
	fmt.Println("ghmirror", version.String())
}
