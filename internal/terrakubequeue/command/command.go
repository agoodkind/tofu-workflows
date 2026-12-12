// Package command defines the Terrakube deployment queue's command line.
package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue"
	"github.com/spf13/cobra"
)

const (
	rootUsage               = "queue"
	deployCommandName       = "deploy"
	deployUsage             = deployCommandName + " <deployment> <checkout>"
	matrixCommandName       = "matrix"
	matrixUsage             = matrixCommandName + " <checkout> <" + matrixDeployMode + "|" + matrixPreviewMode + ">"
	affectedCommandName     = "affected"
	affectedUsage           = affectedCommandName + " <checkout> <root> <base> <head>"
	submitCommandName       = "submit"
	submitUsage             = submitCommandName + " [<checkout> <base> <head>]"
	planCommandName         = "plan"
	planUsage               = planCommandName + " [<checkout> <base> <head> <branch> <pr-number>]"
	commentPRFlagName       = "comment-pr"
	reservedHelpCommandName = "_help"
	matrixDeployMode        = "deploy"
	matrixPreviewMode       = "preview"
	deployArgCount          = 2
	matrixArgCount          = 2
	affectedArgCount        = 4
	submitArgCount          = 3
	planArgCount            = 5
	checkoutPathEnv         = "TERRAKUBE_CHECKOUT_PATH"
	targetCommitEnv         = "TERRAKUBE_TARGET_COMMIT"
	githubWorkspaceEnv      = "GITHUB_WORKSPACE"
	githubEventNameEnv      = "GITHUB_EVENT_NAME"
	githubEventPathEnv      = "GITHUB_EVENT_PATH"
	githubSHAEnv            = "GITHUB_SHA"
	currentDirectoryPath    = "."
	pushEventName           = "push"
	workflowDispatchEvent   = "workflow_dispatch"
	pullRequestEventName    = "pull_request"
	zeroCommitSHA           = "0000000000000000000000000000000000000000"
)

var (
	errMatrixMode = errors.New(
		"matrix mode must be " + matrixDeployMode + " or " + matrixPreviewMode,
	)
	errSubmitArgs = errors.New(
		"submit accepts either 0 arguments or <checkout> <base> <head>",
	)
	errPlanArgs = errors.New(
		"plan accepts either 0 arguments or <checkout> <base> <head> <branch> <pr-number>",
	)
	errInvalidPRNumber = errors.New("pull request number must be a positive integer")
	errCheckoutPath    = errors.New(
		"set " + githubWorkspaceEnv + " or an absolute " + checkoutPathEnv,
	)
	errUnsupportedEvent = errors.New("unsupported " + githubEventNameEnv)
	errMissingEventPath = errors.New(
		githubEventPathEnv + " is required for " + pushEventName + " and " +
			pullRequestEventName + " events",
	)
	errMissingCommit = errors.New(
		"could not determine commit SHA from GitHub Actions environment",
	)
	errMissingPullRequest = errors.New(
		"pull_request payload must include number, base.sha, head.sha, and head.ref",
	)
)

type githubEventPayload struct {
	Before string `json:"before"`
	After  string `json:"after"`
	Inputs struct {
		Commit string `json:"commit"`
	} `json:"inputs"`
	PullRequest struct {
		Number int `json:"number"`
		Base   struct {
			SHA string `json:"sha"`
		} `json:"base"`
		Head struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
}

// Operations defines the queue operations available through the command line.
type Operations interface {
	Deploy(ctx context.Context, deployment, checkout string) error
	Matrix(
		ctx context.Context,
		checkout string,
		includeDisabled bool,
	) ([]terrakubequeue.Target, error)
	Affected(ctx context.Context, checkout, root, base, head string) (bool, error)
	Submit(ctx context.Context, checkout, base, head string) error
	Plan(ctx context.Context, request terrakubequeue.PlanRequest) error
}

// New constructs the Terrakube deployment queue noun command.
//
// Explicit verb subcommands handle deployment, matrix listing, change
// detection, commit submission, and pull request planning:
//
//   - deploy advances one enrolled target in merge order.
//   - matrix prints deployment targets as JSON.
//   - affected checks whether a commit range changes a target.
//   - submit queues commit jobs from explicit arguments or CI metadata.
//   - plan runs pull request plan-only jobs and updates the PR comment.
//
// Example: with GITHUB_WORKSPACE="/work/configs",
// GITHUB_EVENT_NAME="workflow_dispatch", and
// TERRAKUBE_TARGET_COMMIT="0123456789abcdef0123456789abcdef01234567",
// running submit with zero positional arguments calls
// operations.Submit(ctx, "/work/configs", targetSHA, targetSHA). Passing
// explicit arguments bypasses the GitHub Actions environment lookup:
//
//	cmd := command.New(service)
//	cmd.SetArgs([]string{"submit"})
//	// Invokes service.Submit(ctx, "/work/configs", targetSHA, targetSHA).
//	err := cmd.ExecuteContext(ctx)
func New(operations Operations) *cobra.Command {
	root := &cobra.Command{
		Use:   rootUsage,
		Short: "Submit reviewed commits to Terrakube in merge order",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
		SilenceErrors:         true,
		SilenceUsage:          true,
		DisableFlagsInUseLine: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetHelpCommand(&cobra.Command{
		Use:    reservedHelpCommandName,
		Hidden: true,
	})
	root.AddCommand(
		deployCommand(operations),
		matrixCommand(operations),
		affectedCommand(operations),
		submitCommand(operations),
		planCommand(operations),
	)

	return root
}

func deployCommand(operations Operations) *cobra.Command {
	return &cobra.Command{
		Use:                   deployUsage,
		Short:                 "Advance one enrolled workspace in merge order",
		Args:                  cobra.ExactArgs(deployArgCount),
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := operations.Deploy(cmd.Context(), args[0], args[1]); err != nil {
				slog.ErrorContext(
					cmd.Context(),
					"deploy workspace",
					"workspace",
					args[0],
					"err",
					err,
				)

				return fmt.Errorf("deploy %s: %w", args[0], err)
			}

			return nil
		},
	}
}

func matrixCommand(operations Operations) *cobra.Command {
	return &cobra.Command{
		Use:                   matrixUsage,
		Short:                 "Print the deployment targets as JSON",
		Args:                  validateMatrixArgs,
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			targets, err := operations.Matrix(cmd.Context(), args[0], args[1] == matrixPreviewMode)
			if err != nil {
				return fmt.Errorf("read %s deployment matrix: %w", args[1], err)
			}

			if targets == nil {
				targets = []terrakubequeue.Target{}
			}

			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(targets); err != nil {
				slog.ErrorContext(cmd.Context(), "write target matrix", "err", err)

				return fmt.Errorf("write target matrix: %w", err)
			}

			return nil
		},
	}
}

func validateMatrixArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(matrixArgCount)(cmd, args); err != nil {
		return err
	}

	if args[1] != matrixDeployMode && args[1] != matrixPreviewMode {
		return errMatrixMode
	}

	return nil
}

func affectedCommand(operations Operations) *cobra.Command {
	return &cobra.Command{
		Use:                   affectedUsage,
		Short:                 "Check whether a commit changes a deployment target",
		Args:                  cobra.ExactArgs(affectedArgCount),
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			changed, err := operations.Affected(cmd.Context(), args[0], args[1], args[2], args[3])
			if err != nil {
				return fmt.Errorf("check changes to %s: %w", args[1], err)
			}

			if _, err := fmt.Fprintln(cmd.OutOrStdout(), changed); err != nil {
				slog.ErrorContext(cmd.Context(), "write affected result", "err", err)

				return fmt.Errorf("write affected result: %w", err)
			}

			return nil
		},
	}
}

func submitCommand(operations Operations) *cobra.Command {
	var commentPR bool

	cmd := &cobra.Command{
		Use:                   submitUsage,
		Short:                 "Queue Terrakube jobs with commit IDs in merge order",
		Args:                  validateSubmitArgs,
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			checkout, base, head, err := resolveSubmitInputs(cmd.Context(), args)
			if err != nil {
				slog.ErrorContext(cmd.Context(), "resolve submit inputs", "err", err)

				return err
			}

			ctx := cmd.Context()
			if cmd.Flags().Changed(commentPRFlagName) {
				ctx = terrakubequeue.WithCommentPR(ctx, commentPR)
			}

			if err := operations.Submit(ctx, checkout, base, head); err != nil {
				slog.ErrorContext(
					ctx,
					"submit Terrakube jobs",
					"base",
					base,
					"head",
					head,
					"err",
					err,
				)

				return fmt.Errorf("submit %s..%s: %w", base, head, err)
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(
		&commentPR,
		commentPRFlagName,
		false,
		"Wait for submitted apply jobs and post results on merged pull requests",
	)

	return cmd
}

func planCommand(operations Operations) *cobra.Command {
	return &cobra.Command{
		Use:                   planUsage,
		Short:                 "Run Terrakube plan-only jobs for pull requests and post comments",
		Args:                  validatePlanArgs,
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			request, err := resolvePlanInputs(cmd.Context(), args)
			if err != nil {
				slog.ErrorContext(cmd.Context(), "resolve plan inputs", "err", err)

				return err
			}

			if err := operations.Plan(cmd.Context(), request); err != nil {
				slog.ErrorContext(
					cmd.Context(),
					"plan Terrakube workspaces",
					"pr",
					request.PRNumber,
					"head",
					request.Head,
					"err",
					err,
				)

				return fmt.Errorf("plan PR #%d at %s: %w", request.PRNumber, request.Head, err)
			}

			return nil
		},
	}
}

func validatePlanArgs(_ *cobra.Command, args []string) error {
	if len(args) != 0 && len(args) != planArgCount {
		return errPlanArgs
	}

	return nil
}

func resolvePlanInputs(
	ctx context.Context,
	args []string,
) (terrakubequeue.PlanRequest, error) {
	if len(args) == planArgCount {
		prNumber, err := strconv.Atoi(args[4])
		if err != nil || prNumber <= 0 {
			return terrakubequeue.PlanRequest{}, errInvalidPRNumber
		}

		return terrakubequeue.PlanRequest{
			Checkout: args[0],
			Base:     args[1],
			Head:     args[2],
			Branch:   args[3],
			PRNumber: prNumber,
		}, nil
	}

	checkout, err := resolveCheckoutDir(os.Getenv)
	if err != nil {
		return terrakubequeue.PlanRequest{}, err
	}

	request, err := resolvePullRequestEvent(ctx, os.Getenv)
	if err != nil {
		return terrakubequeue.PlanRequest{}, err
	}

	request.Checkout = checkout

	return request, nil
}

func resolvePullRequestEvent(
	ctx context.Context,
	getenv func(string) string,
) (terrakubequeue.PlanRequest, error) {
	eventName := strings.TrimSpace(getenv(githubEventNameEnv))
	if eventName != pullRequestEventName {
		slog.ErrorContext(
			ctx,
			"unsupported GitHub Actions event for plan",
			"event",
			eventName,
			"err",
			errUnsupportedEvent,
		)

		return terrakubequeue.PlanRequest{}, fmt.Errorf("%w: %q", errUnsupportedEvent, eventName)
	}

	eventPath := strings.TrimSpace(getenv(githubEventPathEnv))
	if eventPath == "" {
		return terrakubequeue.PlanRequest{}, errMissingEventPath
	}

	payload, err := readGitHubEvent(ctx, eventPath)
	if err != nil {
		return terrakubequeue.PlanRequest{}, err
	}

	pullRequest := payload.PullRequest
	base := strings.TrimSpace(pullRequest.Base.SHA)
	head := strings.TrimSpace(pullRequest.Head.SHA)
	branch := strings.TrimSpace(pullRequest.Head.Ref)
	if pullRequest.Number <= 0 || base == "" || head == "" || branch == "" {
		return terrakubequeue.PlanRequest{}, errMissingPullRequest
	}

	return terrakubequeue.PlanRequest{
		Base:     base,
		Head:     head,
		Branch:   branch,
		PRNumber: pullRequest.Number,
	}, nil
}

func validateSubmitArgs(_ *cobra.Command, args []string) error {
	if len(args) != 0 && len(args) != submitArgCount {
		return errSubmitArgs
	}

	return nil
}

func resolveSubmitInputs(ctx context.Context, args []string) (string, string, string, error) {
	if len(args) == submitArgCount {
		return args[0], args[1], args[2], nil
	}

	checkout, err := resolveCheckoutDir(os.Getenv)
	if err != nil {
		return "", "", "", err
	}

	base, head, err := resolveCommitRange(ctx, os.Getenv)
	if err != nil {
		return "", "", "", err
	}

	return checkout, base, head, nil
}

func resolveCheckoutDir(getenv func(string) string) (string, error) {
	checkoutPath := strings.TrimSpace(getenv(checkoutPathEnv))
	workspace := strings.TrimSpace(getenv(githubWorkspaceEnv))

	if checkoutPath == "" || checkoutPath == currentDirectoryPath {
		if workspace == "" {
			return "", errCheckoutPath
		}

		return workspace, nil
	}

	if filepath.IsAbs(checkoutPath) {
		return checkoutPath, nil
	}

	if workspace == "" {
		return "", errCheckoutPath
	}

	return filepath.Join(workspace, checkoutPath), nil
}

func resolveCommitRange(ctx context.Context, getenv func(string) string) (string, string, error) {
	eventName := strings.TrimSpace(getenv(githubEventNameEnv))
	switch eventName {
	case pushEventName:
		return resolvePushRange(ctx, getenv)
	case workflowDispatchEvent:
		return resolveDispatchRange(ctx, getenv)
	default:
		slog.ErrorContext(
			ctx,
			"unsupported GitHub Actions event",
			"event",
			eventName,
			"err",
			errUnsupportedEvent,
		)

		return "", "", fmt.Errorf("%w: %q", errUnsupportedEvent, eventName)
	}
}

func resolvePushRange(ctx context.Context, getenv func(string) string) (string, string, error) {
	eventPath := strings.TrimSpace(getenv(githubEventPathEnv))
	if eventPath == "" {
		return "", "", errMissingEventPath
	}

	payload, err := readGitHubEvent(ctx, eventPath)
	if err != nil {
		return "", "", err
	}

	head := strings.TrimSpace(payload.After)
	if head == "" {
		head = strings.TrimSpace(getenv(githubSHAEnv))
	}

	if head == "" {
		return "", "", errMissingCommit
	}

	base := strings.TrimSpace(payload.Before)
	if base == "" || base == zeroCommitSHA {
		base = head
	}

	return base, head, nil
}

func resolveDispatchRange(ctx context.Context, getenv func(string) string) (string, string, error) {
	target := strings.TrimSpace(getenv(targetCommitEnv))
	if target == "" {
		eventPath := strings.TrimSpace(getenv(githubEventPathEnv))
		if eventPath != "" {
			payload, err := readGitHubEvent(ctx, eventPath)
			if err != nil {
				return "", "", err
			}

			target = strings.TrimSpace(payload.Inputs.Commit)
		}
	}

	if target == "" {
		target = strings.TrimSpace(getenv(githubSHAEnv))
	}

	if target == "" {
		return "", "", errMissingCommit
	}

	return target, target, nil
}

func readGitHubEvent(ctx context.Context, eventPath string) (githubEventPayload, error) {
	cleaned := filepath.Clean(eventPath)
	root, err := os.OpenRoot(filepath.Dir(cleaned))
	if err != nil {
		slog.ErrorContext(ctx, "open GitHub event directory", "path", cleaned, "err", err)

		return githubEventPayload{}, fmt.Errorf("open GitHub event directory: %w", err)
	}
	defer root.Close()

	data, err := root.ReadFile(filepath.Base(cleaned))
	if err != nil {
		slog.ErrorContext(ctx, "read GitHub event payload", "path", cleaned, "err", err)

		return githubEventPayload{}, fmt.Errorf("read GitHub event payload: %w", err)
	}

	var payload githubEventPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		slog.ErrorContext(ctx, "decode GitHub event payload", "path", cleaned, "err", err)

		return githubEventPayload{}, fmt.Errorf("decode GitHub event payload: %w", err)
	}

	return payload, nil
}
