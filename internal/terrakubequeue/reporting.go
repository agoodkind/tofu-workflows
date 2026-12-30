package terrakubequeue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	releaseReportingEnv = "TERRAKUBE_RELEASE_REPORTING"
	reportingAuthEnv    = "TERRAKUBE_RELEASE_TOKEN"
)

var (
	errMissingReporter = errors.New("provide a GitHub App token for release reporting")
	errReleaseSource   = errors.New(
		"check the release manifest commit and current application enrollment",
	)
)

type releaseReports struct {
	apps    []application
	tokens  map[string]string
	failure error
}

func (service Service) releaseReports(apps []application) *releaseReports {
	setting := service.deps.Environment(releaseReportingEnv)
	if setting == "" {
		return nil
	}

	enabled, err := strconv.ParseBool(setting)
	if err != nil {
		return &releaseReports{failure: err}
	}

	if !enabled {
		return nil
	}

	return &releaseReports{apps: apps}
}

func (reports *releaseReports) err() error {
	if reports == nil {
		return nil
	}

	return reports.failure
}

func (reports *releaseReports) record(ctx context.Context, workspace string, err error) {
	if err == nil {
		return
	}

	slog.ErrorContext(
		ctx,
		"report application deployment to GitHub",
		"workspace",
		workspace,
		"err",
		err,
	)
	reports.failure = errors.Join(
		reports.failure,
		fmt.Errorf("report application deployment for %s: %w", workspace, err),
	)
}

func (reports *releaseReports) source(entry Target) (string, string, error) {
	for _, app := range reports.apps {
		current, found := findTargetByWorkspaceID(app.Deployments, entry.WorkspaceID)
		if found && *current.Enabled && current.Root == entry.Root &&
			current.ReleaseManifest == entry.ReleaseManifest {
			return app.Repository, current.releaseEnvironment(), nil
		}
	}

	return "", "", errReleaseSource
}

func changedRelease(head *object.Commit, path string) (string, error) {
	parent, err := head.Parent(0)
	if err != nil {
		slog.Error("read first parent", "path", path, "err", err)

		return "", fmt.Errorf("read first parent %s: %w", path, err)
	}

	file, err := head.File(path)
	if err != nil {
		slog.Error("read release manifest", "path", path, "err", err)

		return "", fmt.Errorf("read release manifest %s: %w", path, err)
	}

	previous, err := parent.File(path)
	if err != nil && !errors.Is(err, object.ErrFileNotFound) {
		slog.Error("read previous release manifest", "path", path, "err", err)

		return "", fmt.Errorf("read previous release manifest %s: %w", path, err)
	}

	if err == nil && file.Hash == previous.Hash {
		return "", nil
	}

	contents, err := file.Contents()
	if err != nil {
		slog.Error("read release", "path", path, "err", err)

		return "", fmt.Errorf("read release %s: %w", path, err)
	}

	var manifest struct {
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal([]byte(contents), &manifest); err != nil ||
		!isCanonicalCommit(manifest.Commit) {
		return "", errReleaseSource
	}

	return manifest.Commit, nil
}

func (runner *dagRunner) startReports(ctx context.Context) {
	reports := runner.cfg.releases
	if reports == nil {
		return
	}

	for index := range runner.nodes {
		node := &runner.nodes[index]
		if node.target.ReleaseManifest == "" {
			continue
		}

		report, err := runner.newReleaseReport(ctx, node.target)
		reports.record(ctx, node.target.Name, err)
		node.report = report
		runner.publishReport(ctx, index)
	}
}

func (runner *dagRunner) newReleaseReport(
	ctx context.Context,
	entry Target,
) (*releaseReport, error) {
	head, err := runner.gate.repo.CommitObject(plumbing.NewHash(runner.headSHA))
	if err != nil {
		slog.ErrorContext(ctx, "read release commit", "workspace", entry.Name, "err", err)

		return nil, fmt.Errorf("read release commit for %s: %w", entry.Name, err)
	}

	sha, err := changedRelease(head, entry.ReleaseManifest)
	if err != nil || sha == "" {
		return nil, err
	}

	repository, environment, err := runner.cfg.releases.source(entry)
	if err != nil {
		return nil, err
	}

	owner, _, _ := strings.Cut(runner.cfg.repository, "/")
	if !strings.HasPrefix(strings.ToLower(repository), strings.ToLower(owner)+"/") {
		return nil, errReleaseSource
	}

	deps := runner.service.deps
	token, err := runner.cfg.releases.repositoryToken(ctx, deps, repository)
	if err != nil {
		return nil, err
	}

	client, err := newGitHubClientWithToken(deps.Environment, repository, token, deps.HTTPClient)
	if err != nil {
		return nil, err
	}

	// A failed attempt allows a fresh job for this Configs commit. A reused job keeps its identity.
	api := runner.service.submitAPIClient(runner.cfg, entry.WorkspaceID)
	jobs, err := api.Lookup(ctx, runner.headSHA)
	if err != nil {
		slog.ErrorContext(ctx, "identify release attempt", "workspace", entry.Name, "err", err)

		return nil, fmt.Errorf("identify release attempt for %s: %w", entry.Name, err)
	}

	attempt := 1

	for _, job := range jobs {
		if isFailureStatus(job.Status) {
			attempt++
		}
	}

	return &releaseReport{
		githubClient: client,
		sha:          sha,
		environment:  environment,
		key: fmt.Sprintf(
			"%s:%s:%s:%d",
			runner.cfg.repository,
			runner.headSHA,
			entry.WorkspaceID,
			attempt,
		),
	}, nil
}

func (runner *dagRunner) hasReports() bool {
	for index := range runner.nodes {
		if runner.nodes[index].report != nil {
			return true
		}
	}

	return false
}

func (runner *dagRunner) interruptReports(ctx context.Context) {
	for index := range runner.nodes {
		node := &runner.nodes[index]
		if node.report == nil {
			continue
		}

		if node.state == nodeSubmitted || node.state == nodePending {
			runner.sendReport(ctx, node, deployError)

			continue
		}

		runner.publishReport(ctx, index)
	}
}

func (runner *dagRunner) publishReport(ctx context.Context, index int) {
	node := &runner.nodes[index]
	if node.report == nil {
		return
	}

	runner.sendReport(ctx, node, node.deploymentState())
}

func (node *dagNode) deploymentState() deploymentState {
	switch {
	case node.job.skipped:
		return deployInactive
	case node.state == nodeBlocked:
		return deployError
	case node.state == nodeFailed:
		return "failure"
	case node.state == nodeSucceeded:
		return "success"
	case node.state == nodeSubmitted && node.job.status != reconcile.StatusPending &&
		node.job.status != reconcile.StatusQueue:
		return deployRunning
	default:
		return deployQueued
	}
}

func (runner *dagRunner) sendReport(ctx context.Context, node *dagNode, state deploymentState) {
	url := formatRunURL(
		runner.cfg.dashboardURL,
		runner.cfg.organization,
		node.target.WorkspaceID,
		node.job.jobID,
	)
	if url == "" {
		url = currentActionsRunURL(runner.service.deps.Environment, runner.cfg.repository)
	}

	err := node.report.publish(ctx, state, url)
	runner.cfg.releases.record(ctx, node.target.Name, err)
}
