// Command terrakube-configs deploys a Configs main revision.
package main

import (
	"log/slog"
	"os"

	"github.com/agoodkind/tofu-workflows/internal/terrakubeexec"
)

func main() {
	slog.Debug("Starting Terrakube deployment")
	os.Exit(terrakubeexec.Main(os.Args))
}
