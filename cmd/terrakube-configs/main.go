// Command terrakube-configs deploys a promoted Configs revision.
package main

import (
	"log/slog"
	"os"

	"github.com/agoodkind/tofu-workflows/internal/terrakubeexec"
)

const (
	successStatus  = 0
	statusLogField = "status"
)

func main() {
	status := terrakubeexec.Main(os.Args)
	if status != successStatus {
		slog.Debug("Terrakube deployment exited", statusLogField, status)
		os.Exit(status)
	}
}
