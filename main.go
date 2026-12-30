// Package main is the CLI entrypoint for gh-dispatch.
package main

import (
	"os"

	"github.com/brian-nunez/gh-dispatch/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
