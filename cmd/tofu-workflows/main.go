// Command tofu-workflows provides OpenTofu workspace validation and Terrakube
// deployment queue workflows under a unified noun/verb CLI.
package main

import (
	"log/slog"
	"os"

	"github.com/agoodkind/tofu-workflows/internal/cli/root"
)

func main() {
	slog.Debug("starting tofu-workflows")
	os.Exit(root.Run())
}
