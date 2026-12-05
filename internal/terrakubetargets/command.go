// GitHub Actions uses this command to select enabled Terrakube workspaces.

package terrakubetargets

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/sethvargo/go-githubactions"
	"github.com/spf13/cobra"
)

const (
	catalogPath          = ".github/terrakube/enrollments.json"
	commandUsage         = "terrakube-targets <checkout>"
	checkoutArgCount     = 1
	repositoryFlag       = "repository"
	githubOutputFlag     = "github-output"
	targetsOutput        = "targets"
	githubOutputVariable = "GITHUB_OUTPUT"
)

var (
	errGitHubOutput        = errors.New("write GITHUB_OUTPUT")
	errMissingGitHubOutput = errors.New("set GITHUB_OUTPUT before using --github-output")
)

// Main selects enabled deployment targets and returns its exit status.
//
// Use a local Configs checkout and optionally select a GitHub repository.
//
//	terrakube-targets ./configs --repository agoodkind/tack
func Main() int {
	command := newCommand(os.ReadFile, setGitHubOutput)
	if err := command.Execute(); err != nil {
		slog.Error("List Terrakube targets", "err", err)

		return 1
	}

	return 0
}

func newCommand(
	readFile func(string) ([]byte, error),
	setOutput func(string, string) error,
) *cobra.Command {
	var repository string
	var githubOutput bool

	command := &cobra.Command{
		Use:           commandUsage,
		Short:         "List enabled Terrakube targets from a local Configs checkout",
		Args:          cobra.ExactArgs(checkoutArgCount),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(command *cobra.Command, args []string) error {
			targets, err := readTargets(readFile, args[0], repository)
			if err != nil {
				return err
			}

			if githubOutput {
				return writeGitHubTargets(setOutput, targets)
			}

			return writeTargets(command.OutOrStdout(), targets)
		},
	}

	command.Flags().StringVar(
		&repository,
		repositoryFlag,
		"",
		"Select an app by its GitHub owner/repo",
	)
	command.Flags().BoolVar(
		&githubOutput,
		githubOutputFlag,
		false,
		"Write deployment targets to GITHUB_OUTPUT",
	)

	return command
}

func readTargets(
	readFile func(string) ([]byte, error),
	checkout string,
	repository string,
) ([]Target, error) {
	filename := filepath.Join(checkout, catalogPath)
	data, err := readFile(filename)
	if err != nil {
		slog.Error("Read deployment catalog", "file", filename, "err", err)

		return nil, fmt.Errorf("read deployment catalog %q: %w", filename, err)
	}

	targets, err := selectTargets(data, repository)
	if err != nil {
		slog.Error("Select deployment targets", "file", filename, "err", err)

		return nil, fmt.Errorf("%s: %w", filename, err)
	}

	return targets, nil
}

func writeTargets(output io.Writer, targets []Target) error {
	if err := json.NewEncoder(output).Encode(targets); err != nil {
		slog.Error("Write deployment targets", "err", err)

		return fmt.Errorf("write deployment targets: %w", err)
	}

	return nil
}

func writeGitHubTargets(setOutput func(string, string) error, targets []Target) error {
	data, err := json.Marshal(targets)
	if err != nil {
		slog.Error("Encode deployment targets", "err", err)

		return fmt.Errorf("encode deployment targets: %w", err)
	}

	return setOutput(targetsOutput, string(data))
}

func setGitHubOutput(key, value string) error {
	if os.Getenv(githubOutputVariable) == "" {
		return errMissingGitHubOutput
	}

	var outputErr error
	func() {
		defer func() {
			if failure := recover(); failure != nil {
				outputErr = fmt.Errorf("%w: %v", errGitHubOutput, failure)
			}
		}()

		githubactions.SetOutput(key, value)
	}()

	return outputErr
}
