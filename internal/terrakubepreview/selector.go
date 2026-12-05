package terrakubepreview

import (
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
)

const (
	selectorName       = "terrakube-queue"
	selectorModulePath = "github.com/agoodkind/tofu-workflows/cmd/terrakube-queue"
	buildRevisionKey   = "vcs.revision"
	buildModifiedKey   = "vcs.modified"
	cleanBuildValue    = "false"
)

var (
	errSelector = errors.New("install terrakube-preview and terrakube-queue built from the same clean revision with VCS metadata")
	errDecision = errors.New("the root selector returned an invalid decision")
)

func selectRoot(ctx context.Context, root, base, head string) (bool, error) {
	executable, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("locate preview executable: %w", err)
	}

	selectorBinary := filepath.Join(filepath.Dir(executable), selectorName)
	info, err := buildinfo.ReadFile(selectorBinary)
	if err != nil {
		slog.Error("Could not read root selector build information", "err", err)

		return false, fmt.Errorf("open root selector: %w", err)
	}

	preview, ok := debug.ReadBuildInfo()
	if !ok {
		return false, errSelector
	}

	if err := validateSelector(info, preview); err != nil {
		return false, err
	}

	// Run the queue binary from the preview's build revision after validating its metadata.
	// #nosec G204 G702 -- Validated binaries receive literal arguments without a shell.
	cmd := exec.CommandContext(ctx, selectorBinary, "affected", ".", root, base, head)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_NO_REPLACE_OBJECTS=1"}
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("select affected workspace %s: %w", root, err)
	}

	value := strings.TrimSpace(string(out))
	if value != "true" && value != "false" {
		return false, errDecision
	}

	return value == "true", nil
}

func validateSelector(selector, preview *debug.BuildInfo) error {
	if selector == nil || selector.Path != selectorModulePath {
		return errSelector
	}

	expected := cleanBuildRevision(preview)
	if expected == "" || cleanBuildRevision(selector) != expected {
		return errSelector
	}

	return nil
}

func cleanBuildRevision(info *debug.BuildInfo) string {
	if info == nil {
		return ""
	}

	var revision, modified string
	for _, setting := range info.Settings {
		switch setting.Key {
		case buildRevisionKey:
			revision = setting.Value
		case buildModifiedKey:
			modified = setting.Value
		}
	}

	if modified != cleanBuildValue {
		return ""
	}

	return revision
}

func affectedWorkspaces(
	ctx context.Context,
	base string,
	head string,
	selectAffected func(context.Context, string, string, string) (bool, error),
) ([]string, error) {
	var selected []string

	for _, root := range []struct{ path, workspace string }{
		{"opentofu/suburban/tack-qa", os.Getenv("TERRAKUBE_PREVIEW_QA_ID")},
		{"opentofu/vault/tack-prod", os.Getenv("TERRAKUBE_PREVIEW_PROD_ID")},
	} {
		if !uuid.MatchString(root.workspace) {
			return nil, errWorkspace
		}

		affected, err := selectAffected(ctx, root.path, base, head)
		if err != nil {
			return nil, err
		}

		if affected {
			selected = append(selected, root.workspace)
		}
	}

	return selected, nil
}
