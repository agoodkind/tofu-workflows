// Package release implements the release Cobra command tree.
package release

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/cli"
	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue"
	"github.com/spf13/cobra"
)

const (
	defaultDirectory     = "."
	defaultBranch        = "main"
	requestTimeout       = 30 * time.Second
	releaseSourceRepoEnv = "TERRAKUBE_RELEASE_SOURCE_REPOSITORY"
	releaseCommitEnv     = "TERRAKUBE_RELEASE_COMMIT"
	releaseDigestsEnv    = "TERRAKUBE_RELEASE_DIGESTS"
	releaseRepositoryEnv = "TERRAKUBE_RELEASE_REPOSITORY"
	releaseBranchEnv     = "TERRAKUBE_RELEASE_BRANCH"
	releaseDirectoryEnv  = "TERRAKUBE_RELEASE_DIRECTORY"
	githubRepositoryEnv  = "GITHUB_REPOSITORY"
	flagSourceRepository = "source-repository"
	flagCommit           = "commit"
	flagDigests          = "digests"
	flagRepository       = "repository"
	flagBranch           = "branch"
	flagDirectory        = "directory"
)

// NewCmd builds the release noun command and its update subcommand.
//
// Flags and environment variables supply the source repository, commit SHA,
// digest map JSON, target repository, branch, and checkout directory before
// delegating manifest updates to terrakubequeue.Service.UpdateRelease.
//
// Example: construct the release command and print its help output.
//
//	var out bytes.Buffer
//	factory := &cli.Factory{IOStreams: &cli.IOStreams{In: strings.NewReader(""), Out: &out, Err: &out}}
//	cmd := release.NewCmd(factory)
//	cmd.SetArgs([]string{"--help"})
//	err := cmd.Execute()
//	fmt.Println(err, strings.Contains(out.String(), "update")) // <nil> true
func NewCmd(factory *cli.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "release",
		Short: "Update enrolled release manifests through the GitHub API",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
		SilenceUsage: true,
	}
	cmd.SetIn(factory.IOStreams.In)
	cmd.SetOut(factory.IOStreams.Out)
	cmd.SetErr(factory.IOStreams.Err)
	cmd.AddCommand(newUpdateCmd())

	return cmd
}

type updateOptions struct {
	sourceRepository string
	commit           string
	digestsRaw       string
	repository       string
	branch           string
	directory        string
}

func newUpdateCmd() *cobra.Command {
	opts := updateOptions{
		sourceRepository: "",
		commit:           "",
		digestsRaw:       "",
		repository:       "",
		branch:           defaultBranch,
		directory:        defaultDirectory,
	}

	cmd := &cobra.Command{
		Use:          "update",
		Short:        "Update enrolled release manifest files for a source repository",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUpdate(cmd, opts)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(
		&opts.sourceRepository,
		flagSourceRepository,
		"",
		"Source application repository in owner/repo form",
	)
	flags.StringVar(
		&opts.commit,
		flagCommit,
		"",
		"Full 40-character lowercase hexadecimal source commit SHA",
	)
	flags.StringVar(
		&opts.digestsRaw,
		flagDigests,
		"",
		"JSON object mapping lowercase snake_case digest keys to sha256:<64 hex> values",
	)
	flags.StringVar(
		&opts.repository,
		flagRepository,
		"",
		"Target configuration repository in owner/repo form",
	)
	flags.StringVar(
		&opts.branch,
		flagBranch,
		defaultBranch,
		"Target branch in the configuration repository",
	)
	flags.StringVar(
		&opts.directory,
		flagDirectory,
		defaultDirectory,
		"Checkout directory containing reviewed enrollments",
	)

	return cmd
}

func runUpdate(cmd *cobra.Command, opts updateOptions) error {
	sourceRepository := resolveFlag(
		cmd,
		flagSourceRepository,
		opts.sourceRepository,
		releaseSourceRepoEnv,
	)
	commit := resolveFlag(cmd, flagCommit, opts.commit, releaseCommitEnv)
	digestsRaw := resolveFlag(cmd, flagDigests, opts.digestsRaw, releaseDigestsEnv)
	repository := resolveFlag(cmd, flagRepository, opts.repository, releaseRepositoryEnv)
	if repository == "" {
		repository = strings.TrimSpace(os.Getenv(githubRepositoryEnv))
	}

	branch := resolveFlag(cmd, flagBranch, opts.branch, releaseBranchEnv)
	directory := resolveFlag(cmd, flagDirectory, opts.directory, releaseDirectoryEnv)

	digests, err := terrakubequeue.ParseReleaseDigests(digestsRaw)
	if err != nil {
		slog.ErrorContext(cmd.Context(), "parse release digests", "err", err)

		return fmt.Errorf("parse release digests: %w", err)
	}

	client := &http.Client{
		Timeout: requestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	service := terrakubequeue.NewService(terrakubequeue.Dependencies{
		Environment: os.Getenv,
		Token:       nil,
		HTTPClient:  client,
		Wait:        nil,
	})

	if err := service.UpdateRelease(
		cmd.Context(),
		terrakubequeue.ReleaseUpdateRequest{
			Directory:        directory,
			Repository:       repository,
			Branch:           branch,
			SourceRepository: sourceRepository,
			Commit:           commit,
			Digests:          digests,
		},
	); err != nil {
		slog.ErrorContext(cmd.Context(), "update release manifests", "err", err)

		return fmt.Errorf("update release manifests: %w", err)
	}

	return nil
}

func resolveFlag(cmd *cobra.Command, flagName, current, envKey string) string {
	if cmd.Flags().Changed(flagName) {
		return current
	}

	if value := strings.TrimSpace(os.Getenv(envKey)); value != "" {
		return value
	}

	return current
}
