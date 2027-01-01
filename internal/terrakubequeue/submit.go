package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

var (
	errCommitOutsideMain   = errors.New("commit is outside main first-parent history")
	errRootCommit          = errors.New("cannot compute parent diff for a root commit")
	errInvalidCommentPR    = errors.New(commentPREnv + " must be a boolean")
	errInvalidCommitStatus = errors.New(commitStatusEnv + " must be a boolean")
	errRerunForbidden      = errors.New(
		"manual workflow re-runs of Terrakube apply are forbidden; " +
			"start a new apply directly in Terrakube on the latest main commit",
	)
	errSubmitRepository = errors.New(
		promotionRepositoryEnv + " or " + githubRepositoryEnv +
			" must be a GitHub owner/repository name",
	)
)

type (
	commentPRContextKey    struct{}
	commitStatusContextKey struct{}
)

const (
	statusRunningText   = "Running Terrakube apply"
	statusSucceededText = "Terrakube apply succeeded"
	githubRunAttemptEnv = "GITHUB_RUN_ATTEMPT"
	firstRunAttempt     = 1
)

// WithCommentPR sets a context override for TERRAKUBE_COMMENT_PR on Submit.
//
// Passing enabled=true makes Submit wait for submitted apply jobs and update a
// sticky comment on each commit's merged pull request. Passing enabled=false
// disables pull request commenting even when TERRAKUBE_COMMENT_PR=true.
//
// Example: an explicit flag overrides the environment for one run.
//
//	Input: TERRAKUBE_COMMENT_PR=false, --comment-pr=true
//	Result: Submit waits for the apply and updates the merged pull request.
func WithCommentPR(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, commentPRContextKey{}, enabled)
}

// CommentPR reports whether WithCommentPR set an explicit comment-pr override
// on ctx.
//
// Example: a caller explicitly disables comments.
//
//	Input: --comment-pr=false
//	Result: false, true
func CommentPR(ctx context.Context) (bool, bool) {
	value, ok := ctx.Value(commentPRContextKey{}).(bool)

	return value, ok
}

// WithCommitStatus sets a context override for TERRAKUBE_COMMIT_STATUS on
// Submit.
//
// Passing enabled=true makes Submit publish pending, success, and failure
// GitHub Commit Status updates on each processed commit SHA.
//
// Example: an explicit flag enables commit status reporting for one run.
//
//	Input: TERRAKUBE_COMMIT_STATUS=false, --commit-status=true
//	Result: Submit updates the terrakube/apply Commit Status on each commit.
func WithCommitStatus(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, commitStatusContextKey{}, enabled)
}

// CommitStatus reports whether WithCommitStatus set an explicit commit-status
// override on ctx.
//
// Example: a caller explicitly enables commit status reporting.
//
//	Input: --commit-status=true
//	Result: true, true
func CommitStatus(ctx context.Context) (bool, bool) {
	value, ok := ctx.Value(commitStatusContextKey{}).(bool)

	return value, ok
}

type commitStatusReporter struct {
	client    *githubClient
	targetURL string
	enabled   bool
	lastKey   string
}

func (reporter *commitStatusReporter) update(
	ctx context.Context,
	sha string,
	state string,
	description string,
) error {
	if !reporter.enabled || reporter.client == nil {
		return nil
	}

	key := sha + "|" + state + "|" + description
	if reporter.lastKey == key {
		return nil
	}

	if err := reporter.client.createCommitStatus(
		ctx,
		sha,
		state,
		description,
		reporter.targetURL,
	); err != nil {
		return err
	}

	reporter.lastKey = key

	return nil
}

type commitStep struct {
	base string
	head string
}

type submitConfig struct {
	reviewedTemplate   string
	reviewedPlan       string
	approval           *maintenanceApproval
	releases           *releaseReports
	baseURL            string
	organization       string
	template           string
	templates          map[string]TemplatePair
	workspaceTemplates map[string]TemplatePair
	criticalWorkspaces map[string]bool
	dashboardURL       string
	repository         string
	expectedOrigin     string
}

// Submit queues native Terrakube jobs with commit IDs in Git merge order for
// workspaces that a commit enables or changes. Each commit supplies its own
// roots and shared inputs. Current main authorizes the workspace and API.
//
// Submit skips commits that already have a matching Terrakube job. When base
// equals head, Submit compares head against its first parent. Submit reads
// Terrakube API settings from environment variables and falls back to the
// reviewed enrollment's terrakube configuration, and reads the repository from
// PROMOTION_GITHUB_REPOSITORY or GITHUB_REPOSITORY.
//
// Example: commit A changes a shared module that alpha imports. Commit B
// enables beta without editing its files.
//
//	Input: commits A and B
//	Result: one job for alpha at A and one for beta at B
func (service Service) Submit(ctx context.Context, checkout, base, head string) error {
	if err := service.rejectWorkflowRerun(ctx, checkout, base, head); err != nil {
		return err
	}

	baseSHA := canonicalCommit(base)
	headSHA := canonicalCommit(head)
	if baseSHA == "" || headSHA == "" {
		return errRevision
	}

	loaded, err := readEnrollment(ctx, checkout)
	if err != nil {
		return err
	}

	cfg, err := service.readSubmitConfig(loaded.terrakube)
	if err != nil {
		return err
	}

	cfg.criticalWorkspaces = loaded.criticalWorkspaces

	commentPR, err := service.shouldCommentPR(ctx)
	if err != nil {
		return err
	}

	commitStatus, err := service.shouldReportCommitStatus(ctx)
	if err != nil {
		return err
	}

	cfg.releases = service.releaseReports(loaded.apps)
	targets := enabledDirectTargets(loaded.targets)
	if len(targets) == 0 {
		return nil
	}

	repo, err := gitSource{Directory: checkout}.repository()
	if err != nil {
		return err
	}

	steps, err := firstParentSteps(ctx, repo, baseSHA, headSHA)
	if err != nil {
		return err
	}

	ghClient, err := service.optionalGitHubClient(cfg.repository, commitStatus)
	if err != nil {
		return err
	}

	statusReporter := commitStatusReporter{
		client:    ghClient,
		targetURL: currentActionsRunURL(service.deps.Environment, cfg.repository),
		enabled:   commitStatus,
	}
	gate := newDependencyGate(
		repo,
		cfg,
		targets,
		ghClient,
		service.deps.Environment,
		&statusReporter,
	)

	verified := map[string]bool{}

	for _, step := range steps {
		if err := service.submitStep(
			ctx,
			repo,
			cfg,
			targets,
			verified,
			gate,
			&statusReporter,
			step,
			commentPR,
		); err != nil {
			slog.ErrorContext(ctx, "submit Terrakube commit", "commit", step.head, "err", err)

			return errors.Join(err, cfg.releases.err())
		}
	}

	return cfg.releases.err()
}

func (service Service) shouldCommentPR(ctx context.Context) (bool, error) {
	if override, ok := CommentPR(ctx); ok {
		return override, nil
	}

	raw := strings.TrimSpace(service.deps.Environment(commentPREnv))
	if raw == "" {
		return false, nil
	}

	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		slog.ErrorContext(ctx, "parse comment-pr setting", "value", raw, "err", err)

		return false, fmt.Errorf("%w: %q", errInvalidCommentPR, raw)
	}

	return enabled, nil
}

func (service Service) shouldReportCommitStatus(ctx context.Context) (bool, error) {
	if override, ok := CommitStatus(ctx); ok {
		return override, nil
	}

	raw := strings.TrimSpace(service.deps.Environment(commitStatusEnv))
	if raw == "" {
		return false, nil
	}

	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		slog.ErrorContext(ctx, "parse commit-status setting", "value", raw, "err", err)

		return false, fmt.Errorf("%w: %q", errInvalidCommitStatus, raw)
	}

	return enabled, nil
}

func (service Service) optionalGitHubClient(
	repository string,
	required bool,
) (*githubClient, error) {
	token := strings.TrimSpace(
		resolveSetting(
			service.deps.Environment(githubAuthEnv),
			service.deps.Environment(ghAuthEnv),
		),
	)
	if token == "" {
		if required {
			return nil, errMissingGitHubToken
		}

		return nil, nil
	}

	client, err := newGitHubClientWithToken(
		service.deps.Environment,
		repository,
		token,
		service.deps.HTTPClient,
	)
	if err != nil {
		return nil, err
	}

	return &client, nil
}

func (service Service) submitAPIClient(cfg submitConfig, workspaceID string) apiClient {
	template := cfg.template
	reviewedTemplate := cfg.reviewedTemplate
	var lookupTemplates []string

	if pair, ok := cfg.workspaceTemplates[workspaceID]; ok {
		template = pair.Apply
		if pair.ReviewedApply != "" {
			reviewedTemplate = pair.ReviewedApply
		} else if len(cfg.templates) > 1 {
			reviewedTemplate = ""
		}
	} else if len(cfg.templates) > 1 {
		lookupTemplates = allApplyTemplates(cfg.templates, cfg.template, cfg.reviewedTemplate)
	}

	return apiClient{
		BaseURL:          cfg.baseURL,
		Organization:     cfg.organization,
		Workspace:        workspaceID,
		Template:         template,
		ReviewedTemplate: reviewedTemplate,
		LookupTemplates:  lookupTemplates,
		Audience:         deploymentAudience,
		Token:            service.deps.Token,
		Client:           service.deps.HTTPClient,
	}
}

func (service Service) rejectWorkflowRerun(
	ctx context.Context,
	checkout string,
	base string,
	head string,
) error {
	if service.deps.Environment == nil {
		return nil
	}

	raw := strings.TrimSpace(service.deps.Environment(githubRunAttemptEnv))
	if raw == "" {
		return nil
	}

	attempt, err := strconv.Atoi(raw)
	if err != nil {
		slog.ErrorContext(ctx, "parse GITHUB_RUN_ATTEMPT", "value", raw, "err", err)

		return fmt.Errorf("parse %s %q: %w", githubRunAttemptEnv, raw, err)
	}

	if attempt <= firstRunAttempt {
		return nil
	}

	dashboardURL, orgID, workspaces := service.rerunAffectedWorkspaces(ctx, checkout, base, head)
	guidance := formatRetryGuidance(dashboardURL, orgID, workspaces)

	if service.deps.Output != nil {
		streamer := newJobStreamer(service.deps.Output)
		if guidance != "" {
			streamer.write(guidance + streamNewline)
		} else {
			streamer.write(errRerunForbidden.Error() + streamNewline)
		}
	}

	slog.ErrorContext(
		ctx,
		"refusing GitHub Actions re-run of Terrakube apply",
		"attempt",
		attempt,
		"err",
		errRerunForbidden,
	)

	if guidance != "" {
		return fmt.Errorf(
			"%w (%s=%d)\n%s",
			errRerunForbidden,
			githubRunAttemptEnv,
			attempt,
			guidance,
		)
	}

	return fmt.Errorf("%w (%s=%d)", errRerunForbidden, githubRunAttemptEnv, attempt)
}

func (service Service) rerunAffectedWorkspaces(
	ctx context.Context,
	checkout string,
	base string,
	head string,
) (string, string, []retryWorkspace) {
	loaded, err := readEnrollment(ctx, checkout)
	if err != nil {
		return "", "", nil
	}

	var fallbackOrgID, fallbackDashboardURL string
	if loaded.terrakube != nil {
		fallbackOrgID = loaded.terrakube.OrganizationID
		fallbackDashboardURL = loaded.terrakube.DashboardURL
	}

	orgID := resolveSetting(service.deps.Environment(organizationIDEnv), fallbackOrgID)
	dashboardURL := strings.TrimSpace(
		resolveSetting(service.deps.Environment(dashboardURLEnv), fallbackDashboardURL),
	)

	targets := enabledDirectTargets(loaded.targets)
	if len(targets) == 0 {
		return dashboardURL, orgID, nil
	}

	baseSHA := canonicalCommit(base)
	headSHA := canonicalCommit(head)
	if baseSHA == "" || headSHA == "" {
		return dashboardURL, orgID, nil
	}

	repo, err := gitSource{Directory: checkout}.repository()
	if err != nil {
		return dashboardURL, orgID, nil
	}

	steps, err := firstParentSteps(ctx, repo, baseSHA, headSHA)
	if err != nil {
		return dashboardURL, orgID, nil
	}

	seen := map[string]bool{}

	var workspaces []retryWorkspace

	for _, step := range steps {
		selected, err := step.affectedTargets(ctx, repo, targets)
		if err != nil {
			return dashboardURL, orgID, nil
		}

		for _, entry := range selected {
			if seen[entry.WorkspaceID] {
				continue
			}

			seen[entry.WorkspaceID] = true
			workspaces = append(
				workspaces,
				retryWorkspace{
					name: entry.Name,
					id:   entry.WorkspaceID,
				},
			)
		}
	}

	return dashboardURL, orgID, workspaces
}

func (service Service) readSubmitConfig(fallback *TerrakubeConfig) (submitConfig, error) {
	env := service.deps.Environment
	repository := resolveSetting(env(promotionRepositoryEnv), env(githubRepositoryEnv))
	if !repoName.MatchString(repository) || !validRepoPath(repository) {
		return submitConfig{}, errSubmitRepository
	}

	var fallbackAPIURL, fallbackOrgID, fallbackTemplateID, fallbackDashboardURL string
	if fallback != nil {
		fallbackAPIURL = fallback.APIURL
		fallbackOrgID = fallback.OrganizationID
		fallbackTemplateID = fallback.TemplateID
		fallbackDashboardURL = fallback.DashboardURL
	}

	cfg := submitConfig{
		reviewedTemplate: env(reviewedApplyEnv),
		reviewedPlan:     env(reviewedPlanEnv),
		baseURL:          resolveSetting(env(apiURLEnv), fallbackAPIURL),
		organization:     resolveSetting(env(organizationIDEnv), fallbackOrgID),
		template:         resolveSetting(env(templateIDEnv), fallbackTemplateID),
		dashboardURL: strings.TrimSpace(
			resolveSetting(env(dashboardURLEnv), fallbackDashboardURL),
		),
		repository:     repository,
		expectedOrigin: githubHTTPSOrigin + repository,
	}
	var fallbackPlanTemplate string
	if fallback != nil {
		fallbackPlanTemplate = fallback.PlanTemplateID
	}

	cfg.templates = resolveAllowedTemplates(
		fallback,
		cfg.template,
		resolveSetting(env(planTemplateIDEnv), fallbackPlanTemplate),
		cfg.reviewedPlan,
		cfg.reviewedTemplate,
	)
	cfg.workspaceTemplates = map[string]TemplatePair{}
	if cfg.template == "" {
		cfg.template = firstApplyTemplate(cfg.templates)
	}

	if cfg.reviewedTemplate != "" && (!isCanonicalUUID(cfg.reviewedTemplate) ||
		!isCanonicalUUID(cfg.reviewedPlan) || cfg.reviewedPlan == cfg.reviewedTemplate ||
		cfg.template == cfg.reviewedTemplate) {
		return submitConfig{}, errMissingAPISettings
	}

	if cfg.dashboardURL != "" && !validHTTPURL(cfg.dashboardURL) {
		return submitConfig{}, errDashboardURL
	}

	probe := apiClient{
		BaseURL:      cfg.baseURL,
		Organization: cfg.organization,
		Workspace:    cfg.organization,
		Template:     cfg.template,
		Token:        service.deps.Token,
		Client:       service.deps.HTTPClient,
	}
	if err := probe.validate(); err != nil {
		return submitConfig{}, err
	}

	return cfg, nil
}

func resolveSetting(primary, fallback string) string {
	if primary != "" {
		return primary
	}

	return fallback
}

func enabledDirectTargets(entries []Target) []Target {
	var result []Target

	for _, entry := range entries {
		if entry.Enabled != nil && *entry.Enabled && entry.WorkspaceID != "" {
			result = append(result, entry)
		}
	}

	return result
}

func (service Service) submitStep(
	ctx context.Context,
	repo *git.Repository,
	cfg submitConfig,
	targets []Target,
	verified map[string]bool,
	gate *dependencyGate,
	statusReporter *commitStatusReporter,
	step commitStep,
	commentPR bool,
) error {
	selected, err := step.affectedTargets(ctx, repo, targets)
	if err != nil {
		_ = statusReporter.update(ctx, step.head, commitStatusFailure, err.Error())

		return err
	}

	if len(selected) == 0 {
		return statusReporter.update(ctx, step.head, commitStatusSuccess, statusNoWorkspacesText)
	}

	if anyReviewedApplyTemplate(cfg.templates, cfg.reviewedTemplate) &&
		statusReporter.client != nil {
		cfg.approval, err = statusReporter.client.maintenanceApproval(ctx, step.head)
		if err != nil {
			_ = statusReporter.update(ctx, step.head, commitStatusFailure, err.Error())

			return err
		}
	}

	selected = attachAuthorizedDependencies(selected, targets)
	if err := statusReporter.update(
		ctx,
		step.head,
		commitStatusPending,
		statusRunningText,
	); err != nil {
		return err
	}

	if err := service.runCommitDAG(
		ctx,
		cfg,
		selected,
		verified,
		gate,
		statusReporter,
		step.head,
		commentPR,
	); err != nil {
		_ = statusReporter.update(ctx, step.head, commitStatusFailure, err.Error())

		return err
	}

	return statusReporter.update(ctx, step.head, commitStatusSuccess, statusSucceededText)
}

func attachAuthorizedDependencies(selected []Target, authorized []Target) []Target {
	depsByWorkspace := make(map[string][]string, len(authorized))
	for _, entry := range authorized {
		depsByWorkspace[entry.WorkspaceID] = entry.DependsOn
	}

	enriched := make([]Target, len(selected))
	for i, entry := range selected {
		entry.DependsOn = depsByWorkspace[entry.WorkspaceID]
		enriched[i] = entry
	}

	return enriched
}

func (service Service) submitWorkspaceCommit(
	ctx context.Context,
	cfg submitConfig,
	entry Target,
	verified map[string]bool,
	sha string,
) (trackedJob, error) {
	api := service.submitAPIClient(cfg, entry.WorkspaceID)
	if err := api.validate(); err != nil {
		return trackedJob{}, err
	}

	if err := ensureDirectWorkspaceVerified(ctx, api, cfg, entry, verified); err != nil {
		return trackedJob{}, err
	}

	api = service.submitAPIClient(cfg, entry.WorkspaceID)

	existing, err := api.Lookup(ctx, sha)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"lookup Terrakube job",
			"workspace",
			entry.Name,
			"commit",
			sha,
			"err",
			err,
		)

		return trackedJob{}, fmt.Errorf("lookup job for %s at %s: %w", entry.Name, sha, err)
	}

	if reusable, ok := selectReusableSubmitJob(existing); ok {
		slog.InfoContext(
			ctx,
			"Terrakube job already submitted",
			"workspace",
			entry.Name,
			"commit",
			sha,
			"job",
			reusable.ID,
		)

		return trackedJob{
			workspaceName: entry.Name,
			workspaceID:   entry.WorkspaceID,
			jobID:         reusable.ID,
			status:        reusable.Status,
		}, nil
	}

	jobID, err := api.submitWithReview(ctx, cfg, sha)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"submit Terrakube job",
			"workspace",
			entry.Name,
			"commit",
			sha,
			"err",
			err,
		)

		return trackedJob{}, fmt.Errorf("submit job for %s at %s: %w", entry.Name, sha, err)
	}

	slog.InfoContext(
		ctx,
		"submitted Terrakube job",
		"workspace",
		entry.Name,
		"commit",
		sha,
		"job",
		jobID,
	)

	return trackedJob{
		workspaceName: entry.Name,
		workspaceID:   entry.WorkspaceID,
		jobID:         jobID,
		status:        reconcile.StatusPending,
	}, nil
}

func selectReusableSubmitJob(jobs []reconcile.Job) (reconcile.Job, bool) {
	var selected reconcile.Job

	var selectedNum uint64

	found := false

	for _, job := range jobs {
		if isFailureStatus(job.Status) {
			continue
		}

		num, err := strconv.ParseUint(job.ID, decimalBase, jobIDBitSize)
		if !found || (err == nil && num >= selectedNum) {
			selected = job
			selectedNum = num
			found = true
		}
	}

	return selected, found
}

func ensureDirectWorkspaceVerified(
	ctx context.Context,
	api apiClient,
	cfg submitConfig,
	entry Target,
	verified map[string]bool,
) error {
	if verified[entry.WorkspaceID] {
		return nil
	}

	pair, err := api.verifyDirectWorkspace(
		ctx,
		cfg.expectedOrigin,
		cfg.templates,
		cfg.criticalWorkspaces[entry.Name],
	)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"verify direct Terrakube workspace",
			"workspace",
			entry.Name,
			"err",
			err,
		)

		return fmt.Errorf("verify workspace %s: %w", entry.Name, err)
	}

	if cfg.workspaceTemplates != nil {
		cfg.workspaceTemplates[entry.WorkspaceID] = pair
	}

	verified[entry.WorkspaceID] = true

	return nil
}

type applyPRCommentTarget struct {
	github          githubClient
	prNumber        int
	mainPlan, apply stageComment
	active          bool
}

func (service Service) prepareApplyPRComment(
	ctx context.Context,
	cfg submitConfig,
	headSHA string,
) (applyPRCommentTarget, error) {
	token := strings.TrimSpace(
		resolveSetting(
			service.deps.Environment(githubAuthEnv),
			service.deps.Environment(ghAuthEnv),
		),
	)
	if token == "" {
		slog.InfoContext(
			ctx,
			"skipping pull request apply comment without GitHub token",
			"commit",
			headSHA,
		)

		return applyPRCommentTarget{}, nil
	}

	github, err := newGitHubClient(
		service.deps.Environment,
		cfg.repository,
		service.deps.HTTPClient,
	)
	if err != nil {
		return applyPRCommentTarget{}, err
	}

	prNumber, found, err := github.findMergedPR(ctx, headSHA)
	if err != nil {
		slog.ErrorContext(ctx, "lookup merged pull request", "commit", headSHA, "err", err)

		return applyPRCommentTarget{}, fmt.Errorf(
			"lookup merged pull request for %s: %w",
			headSHA,
			err,
		)
	}

	if !found {
		slog.InfoContext(ctx, "no merged pull request found for commit", "commit", headSHA)

		return applyPRCommentTarget{}, nil
	}

	target := applyPRCommentTarget{github: github, prNumber: prNumber, active: true}
	target.mainPlan.id, _, err = github.findStickyComment(ctx, prNumber, mainPlanMarker)
	if err != nil {
		return target, err
	}

	target.apply.id, _, err = github.findStickyComment(ctx, prNumber, applyCommentMarker)

	return target, err
}

type stageComment struct {
	id     int64
	series commentSeries
}

func (target *applyPRCommentTarget) publish(
	ctx context.Context,
	stage *stageComment,
	marker string,
	pages []string,
) error {
	if !target.active {
		return nil
	}

	commentID, err := stage.series.publish(
		ctx,
		target.github,
		target.prNumber,
		stage.id,
		marker,
		pages,
		nil,
	)
	if err != nil {
		slog.ErrorContext(ctx, "update deployment comment", "pr", target.prNumber, "err", err)

		return fmt.Errorf("update deployment comment on PR #%d: %w", target.prNumber, err)
	}

	stage.id = commentID

	return nil
}

func firstParentSteps(
	ctx context.Context,
	repo *git.Repository,
	base string,
	head string,
) ([]commitStep, error) {
	mainTip, err := commitAtRef(repo, originMain)
	if err != nil {
		return nil, err
	}

	headCommit, err := findOnFirstParent(ctx, mainTip, head)
	if err != nil {
		return nil, err
	}

	if base == head {
		return singleCommitStep(ctx, headCommit, head)
	}

	return walkCommitRange(ctx, headCommit, base)
}

func findOnFirstParent(
	ctx context.Context,
	tip *object.Commit,
	target string,
) (*object.Commit, error) {
	cursor := tip
	for cursor.Hash.String() != target {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(ctx, "verify commit on main cancelled", "commit", target, "err", err)

			return nil, fmt.Errorf("verify commit on main: %w", err)
		}

		if cursor.NumParents() == 0 {
			slog.ErrorContext(
				ctx,
				"commit outside main first-parent history",
				"commit",
				target,
				"err",
				errCommitOutsideMain,
			)

			return nil, fmt.Errorf("%w: %s", errCommitOutsideMain, target)
		}

		parent, err := cursor.Parent(0)
		if err != nil {
			slog.ErrorContext(ctx, "read first parent commit", "commit", cursor.Hash, "err", err)

			return nil, fmt.Errorf("read first parent of %s: %w", cursor.Hash, err)
		}

		cursor = parent
	}

	return cursor, nil
}

func singleCommitStep(
	ctx context.Context,
	headCommit *object.Commit,
	head string,
) ([]commitStep, error) {
	if headCommit.NumParents() == 0 {
		slog.ErrorContext(
			ctx,
			"root commit lacks a parent diff",
			"commit",
			head,
			"err",
			errRootCommit,
		)

		return nil, fmt.Errorf("%w: %s", errRootCommit, head)
	}

	parent, err := headCommit.Parent(0)
	if err != nil {
		slog.ErrorContext(ctx, "read first parent commit", "commit", head, "err", err)

		return nil, fmt.Errorf("read first parent of %s: %w", head, err)
	}

	return []commitStep{{base: parent.Hash.String(), head: head}}, nil
}

func walkCommitRange(
	ctx context.Context,
	headCommit *object.Commit,
	base string,
) ([]commitStep, error) {
	var steps []commitStep

	cursor := headCommit

	for cursor.Hash.String() != base {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(ctx, "walk commit range cancelled", "base", base, "err", err)

			return nil, fmt.Errorf("walk commit range: %w", err)
		}

		if cursor.NumParents() == 0 {
			slog.ErrorContext(
				ctx,
				"base commit outside first-parent history",
				"base",
				base,
				"head",
				headCommit.Hash,
				"err",
				reconcile.ErrQueue,
			)

			return nil, fmt.Errorf(
				"%w: base %s is outside %s first-parent history",
				reconcile.ErrQueue,
				base,
				headCommit.Hash.String(),
			)
		}

		parent, err := cursor.Parent(0)
		if err != nil {
			slog.ErrorContext(ctx, "read first parent commit", "commit", cursor.Hash, "err", err)

			return nil, fmt.Errorf("read first parent of %s: %w", cursor.Hash, err)
		}

		steps = append(steps, commitStep{base: parent.Hash.String(), head: cursor.Hash.String()})
		cursor = parent
	}

	slices.Reverse(steps)

	return steps, nil
}
