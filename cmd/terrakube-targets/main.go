// Command terrakube-targets lists enabled deployments from a local checkout.
package main

import (
	"log/slog"
	"os"

	"github.com/agoodkind/tofu-workflows/internal/terrakubetargets"
)

func main() {
	slog.Debug("Listing Terrakube targets")
	os.Exit(terrakubetargets.Main())
}
