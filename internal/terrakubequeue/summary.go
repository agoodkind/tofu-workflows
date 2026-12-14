package terrakubequeue

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

const (
	summaryFilePerm os.FileMode = 0o600
	summaryNewline              = "\n"
)

func writeStepSummary(ctx context.Context, getenv func(string) string, markdown string) error {
	if getenv == nil {
		return nil
	}

	summaryPath := strings.TrimSpace(getenv(githubStepSummaryEnv))
	if summaryPath == "" {
		return nil
	}

	cleaned := filepath.Clean(summaryPath)
	root, err := os.OpenRoot(filepath.Dir(cleaned))
	if err != nil {
		slog.ErrorContext(ctx, "open step summary directory", "path", cleaned, "err", err)

		return fmt.Errorf("open step summary directory %s: %w", filepath.Dir(cleaned), err)
	}
	defer root.Close()

	file, err := root.OpenFile(
		filepath.Base(cleaned),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND,
		summaryFilePerm,
	)
	if err != nil {
		slog.ErrorContext(ctx, "open step summary file", "path", cleaned, "err", err)

		return fmt.Errorf("open step summary %s: %w", cleaned, err)
	}

	if _, err := io.WriteString(file, markdown+summaryNewline); err != nil {
		_ = file.Close()
		slog.ErrorContext(ctx, "write step summary", "path", cleaned, "err", err)

		return fmt.Errorf("write step summary %s: %w", cleaned, err)
	}

	if err := file.Close(); err != nil {
		slog.ErrorContext(ctx, "close step summary", "path", cleaned, "err", err)

		return fmt.Errorf("close step summary %s: %w", cleaned, err)
	}

	return nil
}
