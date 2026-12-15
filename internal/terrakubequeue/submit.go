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
	errCommitOutsideMain = errors.New("commit is outside main first-parent history")
	errRootCommit        = errors.New("cannot compute parent diff for a root commit")
	errInvalidCommentPR  = errors.New(commentPREnv + " must be a boolean")
	errSubmitRepository  = errors.New(
		promotionRepositoryEnv + " or " + githubRepositoryEnv +
			" must be a GitHub owner/repository name",
	)
)

type commentPRContextKey struct{}

// WithCommentPR sets a context override for TERRAKUBE_COMMENT_PR on Submit.
//
// Passing enabled=true makes Submit wait for submitted apply jobs and update a
// sticky comment on each commit's merged pull request. Passing enabled=false
// disables pull request commenting even when TERRAKUBE_COMMENT_PR=true.
//
// Example: enable post-merge apply comments for one Submit invocation.
//
//	ctx := terrakubequeue.WithCommentPR(ctx, true)
//	err := service.Submit(ctx, "./configs", baseSHA, headSHA)
//	fmt.Println(err) // <nil> after polling and commenting on the merged PR
func WithCommentPR(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, commentPRContextKey{}, enabled)
}

// CommentPR reports whether WithCommentPR set an explicit comment-pr override
// on ctx.
//
// Example: inspect whether a caller passed an explicit --comment-pr flag.
//
//	enabled, overridden := terrakubequeue.CommentPR(terrakubequeue.WithCommentPR(ctx, false))
//	fmt.Println(enabled, overridden) // false true
func CommentPR(ctx context.Context) (bool, bool) {
	value, ok := ctx.Value(commentPRContextKey{}).(bool)

	return value, ok
}

type commitStep struct {
	base string
	head string
}

type submitConfig struct {
	baseURL        string
	organization   string
	template       string
	dashboardURL   string
	repository     string
	expectedOrigin string
}

// Submit queues native Terrakube jobs with commit IDs in Git merge order for
// enabled workspaces with changed files or imported modules between base and
// head on main.
//
// Submit skips commits that already have a matching Terrakube job. When base
// equals head, Submit compares head against its first parent. Submit reads
// Terrakube API settings from environment variables and falls back to the
// reviewed enrollment's terrakube configuration, and reads the repository from
// PROMOTION_GITHUB_REPOSITORY or GITHUB_REPOSITORY.
//
// Example: commit A edits a shared module that alpha imports, and commit B
// edits opentofu/beta/main.tf directly while TERRAKUBE_API_URL is unset and
// enrollments.json provides terrakube.api_url.
//
//	// First call queues alpha at commitA and beta at commitB; second call skips both.
//	firstErr := service.Submit(ctx, "./configs", baseSHA, commitB)
//	replayErr := service.Submit(ctx, "./configs", baseSHA, commitB)
//	fmt.Println(firstErr, replayErr) // <nil> <nil>
func (service Service) Submit(ctx context.Context, checkout, base, head string) error {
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

	commentPR, err := service.shouldCommentPR(ctx)
	if err != nil {
		return err
	}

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

	verified := map[string]bool{}

	for _, step := range steps {
		if err := service.submitStep(
			ctx,
			repo,
			checkout,
			cfg,
			targets,
			verified,
			step,
			commentPR,
		); err != nil {
			return err
		}
	}

	return nil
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
		baseURL:      resolveSetting(env(apiURLEnv), fallbackAPIURL),
		organization: resolveSetting(env(organizationIDEnv), fallbackOrgID),
		template:     resolveSetting(env(templateIDEnv), fallbackTemplateID),
		dashboardURL: strings.TrimSpace(
			resolveSetting(env(dashboardURLEnv), fallbackDashboardURL),
		),
		repository:     repository,
		expectedOrigin: githubHTTPSOrigin + repository,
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
	checkout string,
	cfg submitConfig,
	targets []Target,
	verified map[string]bool,
	step commitStep,
	commentPR bool,
) error {
	var jobs []trackedJob

	for _, entry := range targets {
		source := gitSource{Directory: checkout, Root: entry.Root, Shared: entry.Shared}
		affected, err := source.affectedInRepository(ctx, repo, step.base, step.head)
		if err != nil {
			return err
		}

		if !affected {
			continue
		}

		job, err := service.submitWorkspaceCommit(ctx, cfg, entry, verified, step.head)
		if err != nil {
			return err
		}

		jobs = append(jobs, job)
	}

	if !commentPR || len(jobs) == 0 {
		return nil
	}

	return service.commentApplyStep(ctx, cfg, step.head, jobs)
}

func (service Service) submitWorkspaceCommit(
	ctx context.Context,
	cfg submitConfig,
	entry Target,
	verified map[string]bool,
	sha string,
) (trackedJob, error) {
	api := apiClient{
		BaseURL:      cfg.baseURL,
		Organization: cfg.organization,
		Workspace:    entry.WorkspaceID,
		Template:     cfg.template,
		Token:        service.deps.Token,
		Client:       service.deps.HTTPClient,
	}
	if err := api.validate(); err != nil {
		return trackedJob{}, err
	}

	if err := ensureDirectWorkspaceVerified(ctx, api, cfg, entry, verified); err != nil {
		return trackedJob{}, err
	}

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

	jobID, err := api.SubmitCommit(ctx, sha)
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

	if err := api.verifyDirectWorkspace(ctx, cfg.expectedOrigin, cfg.template); err != nil {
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

	verified[entry.WorkspaceID] = true

	return nil
}

type applyPRCommentTarget struct {
	github    githubClient
	prNumber  int
	commentID int64
	active    bool
}

func (service Service) prepareApplyPRComment(
	ctx context.Context,
	cfg submitConfig,
	headSHA string,
	jobs []trackedJob,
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

	commentID, _, err := github.findStickyComment(ctx, prNumber, applyCommentMarker)
	if err != nil {
		slog.ErrorContext(ctx, "find existing apply comment", "pr", prNumber, "err", err)

		return applyPRCommentTarget{}, fmt.Errorf(
			"find existing apply comment on PR #%d: %w",
			prNumber,
			err,
		)
	}

	pendingBody := renderJobComment(
		applyCommentMarker,
		applyCommentHeading,
		runKindApply,
		headSHA,
		cfg.dashboardURL,
		cfg.organization,
		jobs,
		false,
	)

	commentID, err = github.upsertStickyComment(ctx, prNumber, commentID, pendingBody)
	if err != nil {
		slog.ErrorContext(ctx, "post queued apply comment", "pr", prNumber, "err", err)

		return applyPRCommentTarget{}, fmt.Errorf(
			"post queued apply comment on PR #%d: %w",
			prNumber,
			err,
		)
	}

	return applyPRCommentTarget{
		github:    github,
		prNumber:  prNumber,
		commentID: commentID,
		active:    true,
	}, nil
}

func (service Service) commentApplyStep(
	ctx context.Context,
	cfg submitConfig,
	headSHA string,
	jobs []trackedJob,
) error {
	prTarget, err := service.prepareApplyPRComment(ctx, cfg, headSHA, jobs)
	if err != nil {
		return err
	}

	baseClient := apiClient{
		BaseURL:      cfg.baseURL,
		Organization: cfg.organization,
		Template:     cfg.template,
		Audience:     deploymentAudience,
		Token:        service.deps.Token,
		Client:       service.deps.HTTPClient,
	}
	if err := service.pollTrackedJobs(ctx, baseClient, cfg.dashboardURL, jobs); err != nil {
		return err
	}

	if err := populateApplyJobOutputs(ctx, baseClient, jobs); err != nil {
		return err
	}

	finalBody := renderJobComment(
		applyCommentMarker,
		applyCommentHeading,
		runKindApply,
		headSHA,
		cfg.dashboardURL,
		cfg.organization,
		jobs,
		true,
	)
	if err := writeStepSummary(ctx, service.deps.Environment, finalBody); err != nil {
		return err
	}

	if prTarget.active {
		if _, err := prTarget.github.upsertStickyComment(
			ctx,
			prTarget.prNumber,
			prTarget.commentID,
			finalBody,
		); err != nil {
			slog.ErrorContext(
				ctx,
				"update final apply comment",
				"pr",
				prTarget.prNumber,
				"err",
				err,
			)

			return fmt.Errorf("update final apply comment on PR #%d: %w", prTarget.prNumber, err)
		}
	}

	return failedJobsError(ctx, jobs)
}

func populateApplyJobOutputs(
	ctx context.Context,
	baseClient apiClient,
	jobs []trackedJob,
) error {
	for index := range jobs {
		client := baseClient
		client.Workspace = jobs[index].workspaceID

		cleaned, fromApply, err := fetchApplyStepOutput(ctx, client, jobs[index].jobID)
		if err != nil {
			slog.ErrorContext(
				ctx,
				"fetch apply output",
				"workspace",
				jobs[index].workspaceName,
				"job",
				jobs[index].jobID,
				"err",
				err,
			)

			return fmt.Errorf(
				"fetch apply output for %s (job %s): %w",
				jobs[index].workspaceName,
				jobs[index].jobID,
				err,
			)
		}

		jobs[index].counts = extractApplyCounts(jobs[index].status, cleaned)
		if fromApply {
			jobs[index].output = trimApplyOutput(cleaned)
		} else {
			jobs[index].output = trimPlanOutput(cleaned)
		}
	}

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
