// Package workspace implements the workspace Cobra command tree.
package workspace

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/cli"
	"github.com/agoodkind/tofu-workflows/internal/tofuvalidate"
	"github.com/spf13/cobra"
)

const (
	defaultDirectory     = "opentofu"
	validateDirectoryEnv = "TOFU_VALIDATE_DIRECTORY"
	validateExcludeEnv   = "TOFU_VALIDATE_EXCLUDE"
	validateMirrorsEnv   = "TOFU_VALIDATE_PROVIDER_MIRRORS"
	primaryAuthEnv       = "GH_TOKEN"
	fallbackAuthEnv      = "GITHUB_TOKEN"
)

var defaultExcludes = []string{"modules", "hosts", "sites"}

// NewCmd builds the workspace noun command and its validate subcommand.
//
// Flags and environment variables configure workspace discovery, excluded
// directories, and GitHub provider mirrors before delegating execution to
// tofuvalidate.Run.
//
// Example: construct the workspace command and print its help output.
//
//	var out bytes.Buffer
//	factory := &cli.Factory{IOStreams: &cli.IOStreams{In: strings.NewReader(""), Out: &out, Err: &out}}
//	cmd := workspace.NewCmd(factory)
//	cmd.SetArgs([]string{"--help"})
//	err := cmd.Execute()
//	fmt.Println(err, strings.Contains(out.String(), "validate")) // <nil> true
func NewCmd(factory *cli.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workspace",
		Short: "Inspect and validate OpenTofu workspaces",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
		SilenceUsage: true,
	}
	cmd.SetIn(factory.IOStreams.In)
	cmd.SetOut(factory.IOStreams.Out)
	cmd.SetErr(factory.IOStreams.Err)
	cmd.AddCommand(newValidateCmd(factory))

	return cmd
}

func newValidateCmd(factory *cli.Factory) *cobra.Command {
	directory := defaultDirectory
	exclude := append([]string(nil), defaultExcludes...)
	var mirrorFlags []string

	cmd := &cobra.Command{
		Use:          "validate",
		Short:        "Discover OpenTofu workspaces and run init and validate",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !cmd.Flags().Changed("directory") {
				if envDir := strings.TrimSpace(os.Getenv(validateDirectoryEnv)); envDir != "" {
					directory = envDir
				}
			}

			if !cmd.Flags().Changed("exclude") {
				if envExclude := strings.TrimSpace(
					os.Getenv(validateExcludeEnv),
				); envExclude != "" {
					exclude = splitExcludeList(envExclude)
				}
			}

			mirrors, err := resolveMirrors(cmd.Context(), mirrorFlags)
			if err != nil {
				return err
			}

			return tofuvalidate.Run(
				cmd.Context(),
				tofuvalidate.Options{
					Directory:       directory,
					Exclude:         exclude,
					ProviderMirrors: mirrors,
					GitHubToken:     resolveGitHubToken(),
					Stdout:          factory.IOStreams.Out,
					Stderr:          factory.IOStreams.Err,
				},
			)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(
		&directory,
		"directory",
		defaultDirectory,
		"Root directory to scan for OpenTofu workspaces",
	)
	flags.StringSliceVar(
		&exclude,
		"exclude",
		defaultExcludes,
		"Comma-separated directory names to exclude during workspace discovery",
	)
	flags.StringSliceVar(
		&mirrorFlags,
		"provider-mirror",
		nil,
		"Provider mirror mapping in <source>=<owner/repo> form (repeatable)",
	)

	return cmd
}

func splitExcludeList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))

	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}

	return out
}

func resolveMirrors(
	ctx context.Context,
	flagEntries []string,
) ([]tofuvalidate.ProviderMirror, error) {
	envMirrors, err := tofuvalidate.ParseProviderMirrors(os.Getenv(validateMirrorsEnv))
	if err != nil {
		slog.ErrorContext(ctx, "parse environment provider mirrors", "err", err)

		return nil, fmt.Errorf("parse environment provider mirrors: %w", err)
	}

	flagMirrors, err := tofuvalidate.ParseProviderMirrors(strings.Join(flagEntries, "\n"))
	if err != nil {
		slog.ErrorContext(ctx, "parse flag provider mirrors", "err", err)

		return nil, fmt.Errorf("parse flag provider mirrors: %w", err)
	}

	return append(envMirrors, flagMirrors...), nil
}

func resolveGitHubToken() string {
	if token := strings.TrimSpace(os.Getenv(primaryAuthEnv)); token != "" {
		return token
	}

	return strings.TrimSpace(os.Getenv(fallbackAuthEnv))
}
