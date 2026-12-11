// Package cli provides shared command wiring and I/O streams for
// tofu-workflows.
package cli

import (
	"io"
	"os"
)

// IOStreams bundles standard input, output, and error streams for commands.
type IOStreams struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
}

// SystemIOStreams returns IOStreams wired to process standard streams.
//
// Commands read and write through these fields instead of touching os.Std*
// directly so tests can inject buffers.
//
// Example: construct production streams and verify standard output is wired.
//
//	streams := cli.SystemIOStreams()
//	fmt.Println(streams.Out == os.Stdout) // true
func SystemIOStreams() *IOStreams {
	return &IOStreams{
		In:  os.Stdin,
		Out: os.Stdout,
		Err: os.Stderr,
	}
}
