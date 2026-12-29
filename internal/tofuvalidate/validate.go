package tofuvalidate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue"
)

const (
	githubWorkspaceEnv    = "GITHUB_WORKSPACE"
	cliConfigEnv          = "TF_CLI_CONFIG_FILE"
	defaultTofuBinary     = "tofu"
	defaultHTTPTimeout    = 30 * time.Second
	tempDirPattern        = "tofu-validate-*"
	mirrorSubdir          = "mirrors"
	pluginCacheSubdir     = "plugin-cache"
	cliConfigFilename     = "tofurc.hcl"
	workspaceDotDir       = ".terraform"
	workspaceLockFilename = ".terraform.lock.hcl"
	pluginCacheDirPerm    = 0o700
)

var errMissingDirectory = errors.New("workspace directory is required")

// Options configures workspace discovery, provider mirroring, and OpenTofu
// validation execution.
type Options struct {
	Directory       string
	Exclude         []string
	ProviderMirrors []ProviderMirror
	Style           bool
	StyleBaseRef    string
	GitHubToken     string
	APIBaseURL      string
	TofuBinary      string
	GOOS            string
	GOARCH          string
	Stdout          io.Writer
	Stderr          io.Writer
	HTTPClient      *http.Client
}

// Run discovers OpenTofu workspaces under Options.Directory, configures
// optional GitHub provider mirrors, and runs tofu init and tofu validate on
// each workspace.
//
// Relative Directories resolve against GITHUB_WORKSPACE when set. Temporary
// .terraform directories and lockfiles created during init are removed after
// each workspace validates.
//
// Example: validate workspaces under a directory with an explicit tofu binary.
//
//	err := tofuvalidate.Run(ctx, tofuvalidate.Options{
//		Directory: "./opentofu",
//		Exclude:   []string{"modules", "hosts", "sites"},
//		Stdout:    os.Stdout,
//		Stderr:    os.Stderr,
//	})
//	fmt.Println(err) // <nil> when all discovered workspaces validate
func Run(ctx context.Context, opts Options) error {
	rootDir, err := resolveRootDirectory(opts.Directory)
	if err != nil {
		return err
	}

	if opts.Style && strings.TrimSpace(opts.StyleBaseRef) != "" {
		if err := CheckStyle(
			ctx,
			StyleOptions{
				Directory: opts.Directory,
				Exclude:   opts.Exclude,
				BaseRef:   opts.StyleBaseRef,
				Stdout:    opts.Stdout,
			},
		); err != nil {
			return err
		}
	}

	workspaces, err := discoverWorkspaces(rootDir, opts.Exclude)
	if err != nil {
		return err
	}

	if err := terrakubequeue.ValidateEnrollmentInputs(ctx, filepath.Dir(rootDir)); err != nil {
		return fmt.Errorf("validate enrollment inputs: %w", err)
	}

	tempDir, err := os.MkdirTemp("", tempDirPattern)
	if err != nil {
		slog.ErrorContext(ctx, "create temporary validation directory", "err", err)

		return fmt.Errorf("create temporary validation directory: %w", err)
	}

	defer func() { _ = os.RemoveAll(tempDir) }()

	configPath, err := prepareEnvironment(ctx, tempDir, opts)
	if err != nil {
		return err
	}

	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}

	stderr := opts.Stderr
	if stderr == nil {
		stderr = io.Discard
	}

	tofuBinary := strings.TrimSpace(opts.TofuBinary)
	if tofuBinary == "" {
		tofuBinary = defaultTofuBinary
	}

	childEnv := buildChildEnv(os.Environ(), configPath)

	slog.DebugContext(
		ctx,
		"validating OpenTofu workspaces",
		"root",
		rootDir,
		"count",
		len(workspaces),
	)

	for _, workspace := range workspaces {
		displayPath := workspaceDisplayPath(rootDir, workspace)
		if _, err := fmt.Fprintf(stdout, "Validating %s\n", displayPath); err != nil {
			slog.ErrorContext(ctx, "write validation status", "workspace", displayPath, "err", err)

			return fmt.Errorf("write validation status: %w", err)
		}

		if err := validateWorkspace(
			ctx,
			tofuBinary,
			workspace,
			childEnv,
			stdout,
			stderr,
		); err != nil {
			return err
		}
	}

	if _, err := fmt.Fprintf(
		stdout,
		"Validated %d OpenTofu workspaces\n",
		len(workspaces),
	); err != nil {
		slog.ErrorContext(ctx, "write validation summary", "err", err)

		return fmt.Errorf("write validation summary: %w", err)
	}

	return nil
}

func resolveRootDirectory(rawDir string) (string, error) {
	dir := strings.TrimSpace(rawDir)
	if dir == "" {
		return "", errMissingDirectory
	}

	if !filepath.IsAbs(dir) {
		if workspace := strings.TrimSpace(os.Getenv(githubWorkspaceEnv)); workspace != "" {
			dir = filepath.Join(workspace, dir)
		}
	}

	cleaned := filepath.Clean(dir)
	root, err := os.OpenRoot(cleaned)
	if err != nil {
		slog.Error("open workspace directory", "dir", cleaned, "err", err)

		return "", fmt.Errorf("open workspace directory %s: %w", cleaned, err)
	}

	_ = root.Close()

	return cleaned, nil
}

func prepareEnvironment(ctx context.Context, tempDir string, opts Options) (string, error) {
	pluginCacheDir := filepath.Join(tempDir, pluginCacheSubdir)
	if err := os.MkdirAll(pluginCacheDir, pluginCacheDirPerm); err != nil {
		slog.ErrorContext(ctx, "create plugin cache directory", "dir", pluginCacheDir, "err", err)

		return "", fmt.Errorf("create plugin cache directory: %w", err)
	}

	mirrorDir := ""
	if len(opts.ProviderMirrors) > 0 {
		mirrorDir = filepath.Join(tempDir, mirrorSubdir)
		client := opts.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: defaultHTTPTimeout}
		}

		goos := opts.GOOS
		if goos == "" {
			goos = runtime.GOOS
		}

		goarch := opts.GOARCH
		if goarch == "" {
			goarch = runtime.GOARCH
		}

		if err := installMirrors(
			ctx,
			client,
			opts.APIBaseURL,
			opts.GitHubToken,
			mirrorDir,
			goos,
			goarch,
			opts.ProviderMirrors,
		); err != nil {
			return "", err
		}
	}

	configPath := filepath.Join(tempDir, cliConfigFilename)
	if err := writeCLIConfig(
		configPath,
		pluginCacheDir,
		mirrorDir,
		opts.ProviderMirrors,
	); err != nil {
		return "", err
	}

	return configPath, nil
}

func buildChildEnv(baseEnv []string, configPath string) []string {
	prefix := cliConfigEnv + "="
	env := make([]string, 0, len(baseEnv)+1)

	for _, entry := range baseEnv {
		if strings.HasPrefix(entry, prefix) {
			continue
		}

		env = append(env, entry)
	}

	return append(env, prefix+configPath)
}

func workspaceDisplayPath(rootDir, workspace string) string {
	rel, err := filepath.Rel(rootDir, workspace)
	if err != nil || rel == "." {
		return filepath.Base(rootDir)
	}

	return filepath.ToSlash(rel)
}

func validateWorkspace(
	ctx context.Context,
	tofuBinary string,
	workspaceDir string,
	childEnv []string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	defer cleanupWorkspaceArtifacts(workspaceDir)

	if err := runTofu(
		ctx,
		tofuBinary,
		childEnv,
		stdout,
		stderr,
		"-chdir="+workspaceDir,
		"init",
		"-backend=false",
		"-input=false",
		"-no-color",
	); err != nil {
		return err
	}

	return runTofu(
		ctx,
		tofuBinary,
		childEnv,
		stdout,
		stderr,
		"-chdir="+workspaceDir,
		"validate",
		"-no-color",
	)
}

func runTofu(
	ctx context.Context,
	tofuBinary string,
	childEnv []string,
	stdout io.Writer,
	stderr io.Writer,
	args ...string,
) error {
	slog.DebugContext(ctx, "running OpenTofu command", "binary", tofuBinary, "args", args)

	cmd := exec.CommandContext(ctx, tofuBinary, args...)
	cmd.Env = childEnv
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		slog.ErrorContext(
			ctx,
			"OpenTofu command failed",
			"binary",
			tofuBinary,
			"args",
			args,
			"err",
			err,
		)

		return fmt.Errorf("run %s %s: %w", tofuBinary, strings.Join(args, " "), err)
	}

	return nil
}

func cleanupWorkspaceArtifacts(workspaceDir string) {
	slog.Debug("cleaning workspace artifacts", "dir", workspaceDir)
	_ = os.RemoveAll(filepath.Join(workspaceDir, workspaceDotDir))
	_ = os.Remove(filepath.Join(workspaceDir, workspaceLockFilename))
}
