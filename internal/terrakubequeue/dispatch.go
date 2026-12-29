package terrakubequeue

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	git "github.com/go-git/go-git/v5"
)

const (
	dispatchAuthEnv          = "TERRAKUBE_DISPATCH_GITHUB_TOKEN"
	applyWorkflowEnv         = "TERRAKUBE_APPLY_WORKFLOW"
	applyRefEnv              = "TERRAKUBE_APPLY_REF"
	githubServerURLEnv       = "GITHUB_SERVER_URL"
	githubRunIDEnv           = "GITHUB_RUN_ID"
	defaultApplyWorkflowFile = "terrakube-apply.yml"
	defaultApplyRef          = defaultBranch
	statusNoWorkspacesText   = "No enrolled Terrakube workspaces changed"
	statusQueuedText         = "Queued Terrakube apply"
)

// Dispatch walks reviewed first-parent commits in merge order, marks commits
// without affected workspaces as succeeded, and dispatches one per-commit
// Terrakube apply workflow run for every commit that changes an enabled
// workspace.
//
// Example: a stack merge pushes commits A and B where only B changes a
// workspace.
//
//	Input: commits A (docs) and B (alpha)
//	Result: success commit status on A, pending status and apply dispatch on B
func (service Service) Dispatch(ctx context.Context, checkout, base, head string) error {
	baseSHA := canonicalCommit(base)
	headSHA := canonicalCommit(head)
	if baseSHA == "" || headSHA == "" {
		return errRevision
	}

	loaded, err := readEnrollment(ctx, checkout)
	if err != nil {
		return err
	}

	repository, err := service.resolveRepository()
	if err != nil {
		return err
	}

	statusClient, err := newGitHubClient(
		service.deps.Environment,
		repository,
		service.deps.HTTPClient,
	)
	if err != nil {
		return err
	}

	dispatchToken := resolveSetting(
		service.deps.Environment(dispatchAuthEnv),
		resolveSetting(
			service.deps.Environment(githubAuthEnv),
			service.deps.Environment(ghAuthEnv),
		),
	)
	dispatchClient, err := newGitHubClientWithToken(
		service.deps.Environment,
		repository,
		dispatchToken,
		service.deps.HTTPClient,
	)
	if err != nil {
		return err
	}

	targets := enabledDirectTargets(loaded.targets)
	repo, err := gitSource{Directory: checkout}.repository()
	if err != nil {
		return err
	}

	steps, err := firstParentSteps(ctx, repo, baseSHA, headSHA)
	if err != nil {
		return err
	}

	workflowFile := resolveSetting(
		strings.TrimSpace(service.deps.Environment(applyWorkflowEnv)),
		defaultApplyWorkflowFile,
	)
	applyRef := resolveSetting(
		strings.TrimSpace(service.deps.Environment(applyRefEnv)),
		defaultApplyRef,
	)
	dispatcherURL := currentActionsRunURL(service.deps.Environment, repository)

	for _, step := range steps {
		if err := dispatchStep(
			ctx,
			repo,
			targets,
			statusClient,
			dispatchClient,
			workflowFile,
			applyRef,
			dispatcherURL,
			step,
		); err != nil {
			return err
		}
	}

	return nil
}

func dispatchStep(
	ctx context.Context,
	repo *git.Repository,
	targets []Target,
	statusClient githubClient,
	dispatchClient githubClient,
	workflowFile string,
	applyRef string,
	dispatcherURL string,
	step commitStep,
) error {
	selected, err := step.affectedTargets(ctx, repo, targets)
	if err != nil {
		return err
	}

	if len(selected) == 0 {
		slog.InfoContext(ctx, "skipping commit with zero affected workspaces", "commit", step.head)

		return statusClient.createCommitStatus(
			ctx,
			step.head,
			commitStatusSuccess,
			statusNoWorkspacesText,
			dispatcherURL,
		)
	}

	if err := statusClient.createCommitStatus(
		ctx,
		step.head,
		commitStatusPending,
		statusQueuedText,
		dispatcherURL,
	); err != nil {
		return err
	}

	runURL, err := dispatchClient.dispatchWorkflow(
		ctx,
		workflowFile,
		applyRef,
		step.base,
		step.head,
	)
	if err != nil {
		_ = statusClient.createCommitStatus(
			ctx,
			step.head,
			commitStatusFailure,
			"Failed to dispatch Terrakube apply workflow",
			dispatcherURL,
		)

		return err
	}

	if runURL != "" {
		if err := statusClient.createCommitStatus(
			ctx,
			step.head,
			commitStatusPending,
			statusQueuedText,
			runURL,
		); err != nil {
			return err
		}
	}

	slog.InfoContext(
		ctx,
		"dispatched per-commit Terrakube apply workflow",
		"commit",
		step.head,
		"workspaces",
		len(selected),
		"workflow",
		workflowFile,
	)

	return nil
}

func currentActionsRunURL(env func(string) string, repository string) string {
	serverURL := strings.TrimRight(strings.TrimSpace(env(githubServerURLEnv)), httpPathSeparator)
	runID := strings.TrimSpace(env(githubRunIDEnv))
	if serverURL == "" || repository == "" || runID == "" || !validHTTPURL(serverURL) {
		return ""
	}

	return fmt.Sprintf("%s/%s/actions/runs/%s", serverURL, repository, runID)
}
