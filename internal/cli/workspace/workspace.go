// Package workspace implements the workspace Cobra command tree.
package workspace

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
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
	validateStyleEnv     = "TOFU_VALIDATE_STYLE"
	validateBaseRefEnv   = "TOFU_VALIDATE_BASE_REF"
	githubBaseRefEnv     = "GITHUB_BASE_REF"
	primaryAuthEnv       = "GH_TOKEN"
	fallbackAuthEnv      = "GITHUB_TOKEN"
)

var defaultExcludes = []string{"modules", "hosts", "sites"}

// NewCmd builds the workspace noun command with its validate and style
// subcommands.
//
// Flags and environment variables configure workspace discovery, excluded
// directories, declarative style checking, and GitHub provider mirrors before
// delegating execution to tofuvalidate.Run or tofuvalidate.CheckStyle.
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
	cmd.AddCommand(newStyleCmd(factory))

	return cmd
}

func newValidateCmd(factory *cli.Factory) *cobra.Command {
	directory := defaultDirectory
	exclude := append([]string(nil), defaultExcludes...)
	style := true
	baseRef := ""
	var mirrorFlags []string

	cmd := &cobra.Command{
		Use:          "validate",
		Short:        "Discover OpenTofu workspaces and run init and validate",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			directory = resolveDirectory(cmd, directory)
			exclude = resolveExclude(cmd, exclude)

			resolvedStyle, err := resolveStyleEnabled(cmd, style)
			if err != nil {
				return err
			}

			resolvedBaseRef := resolveValidateBaseRef(cmd, baseRef)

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
					Style:           resolvedStyle,
					StyleBaseRef:    resolvedBaseRef,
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
	flags.BoolVar(
		&style,
		"style",
		true,
		"Run declarative OpenTofu style checks when a base ref is configured",
	)
	flags.StringVar(
		&baseRef,
		"base-ref",
		"",
		"Git base ref used to scope style checks (defaults to origin/$GITHUB_BASE_REF)",
	)

	return cmd
}

func newStyleCmd(factory *cli.Factory) *cobra.Command {
	directory := defaultDirectory
	exclude := append([]string(nil), defaultExcludes...)
	baseRef := ""

	cmd := &cobra.Command{
		Use:          "style",
		Short:        "Check OpenTofu files against declarative style rules",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			directory = resolveDirectory(cmd, directory)
			exclude = resolveExclude(cmd, exclude)
			if !cmd.Flags().Changed("base-ref") {
				if envBaseRef := strings.TrimSpace(
					os.Getenv(validateBaseRefEnv),
				); envBaseRef != "" {
					baseRef = envBaseRef
				}
			}

			return tofuvalidate.CheckStyle(
				cmd.Context(),
				tofuvalidate.StyleOptions{
					Directory: directory,
					Exclude:   exclude,
					BaseRef:   baseRef,
					Stdout:    factory.IOStreams.Out,
				},
			)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(
		&directory,
		"directory",
		defaultDirectory,
		"Root directory to scan for OpenTofu files",
	)
	flags.StringSliceVar(
		&exclude,
		"exclude",
		defaultExcludes,
		"Comma-separated top-level directory names treated as non-root modules or inventory",
	)
	flags.StringVar(
		&baseRef,
		"base-ref",
		"",
		"Git base ref used to check only added or modified lines",
	)

	return cmd
}

func resolveDirectory(cmd *cobra.Command, current string) string {
	if cmd.Flags().Changed("directory") {
		return current
	}

	if envDir := strings.TrimSpace(os.Getenv(validateDirectoryEnv)); envDir != "" {
		return envDir
	}

	return current
}

func resolveExclude(cmd *cobra.Command, current []string) []string {
	if cmd.Flags().Changed("exclude") {
		return current
	}

	if envExclude := strings.TrimSpace(os.Getenv(validateExcludeEnv)); envExclude != "" {
		return splitExcludeList(envExclude)
	}

	return current
}

func resolveStyleEnabled(cmd *cobra.Command, current bool) (bool, error) {
	if cmd.Flags().Changed("style") {
		return current, nil
	}

	raw := strings.TrimSpace(os.Getenv(validateStyleEnv))
	if raw == "" {
		return current, nil
	}

	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		slog.ErrorContext(
			cmd.Context(),
			"parse style environment variable",
			"env",
			validateStyleEnv,
			"value",
			raw,
			"err",
			err,
		)

		return false, fmt.Errorf("parse %s=%q: %w", validateStyleEnv, raw, err)
	}

	return parsed, nil
}

func resolveValidateBaseRef(cmd *cobra.Command, current string) string {
	if cmd.Flags().Changed("base-ref") {
		return strings.TrimSpace(current)
	}

	if envBaseRef := strings.TrimSpace(os.Getenv(validateBaseRefEnv)); envBaseRef != "" {
		return envBaseRef
	}

	if ghBaseRef := strings.TrimSpace(os.Getenv(githubBaseRefEnv)); ghBaseRef != "" {
		return "origin/" + ghBaseRef
	}

	return ""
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
