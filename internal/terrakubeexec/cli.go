package terrakubeexec

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

const (
	commandSuccessStatus = 0
	commandFailureStatus = 1
)

// Main executes a deployment from Terrakube and returns its process status.
//
// Terrakube selects a workspace and collects deployment output.
//
//	terrakube-configs vault/tack-prod
func Main(arguments []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := Run(ctx, arguments[1:], os.Environ(), os.Stdout, os.Stderr); err != nil {
		slog.Error("Configs deployment failed", slog.Any(logErrorField, err))

		return commandFailureStatus
	}

	return commandSuccessStatus
}
