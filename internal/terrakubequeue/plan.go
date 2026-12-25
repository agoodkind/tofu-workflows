package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

const (
	prCommentFormat   = "pr-%d"
	allowDestroyLabel = "allow-destroy"
)

var (
	errMissingBranch          = errors.New("pull request head branch is required")
	errInvalidPRNumber        = errors.New("pull request number must be a positive integer")
	errMissingWait            = errors.New("polling wait function is required")
	errTerrakubeRunFailed     = errors.New("one or more Terrakube runs did not succeed")
	errDestructivePlanBlocked = errors.New(
		"plan destroys resources without the allow-destroy label",
	)
)

// PlanRequest specifies the checkout and pull request metadata needed to run
// Terrakube plan-only jobs and update the sticky plan comment.
type PlanRequest struct {
	Checkout string
	Base     string
	Head     string
	Branch   string
	PRNumber int
}

type planConfig struct {
	baseURL         string
	organization    string
	planTemplate    string
	defaultTemplate string
	dashboardURL    string
	expectedOrigin  string
}

// Plan runs Terrakube plan-only jobs for enrolled workspaces changed on a pull
// request, cancels superseded active plan jobs for the same pull request, and
// posts results in a sticky pull request comment.
//
// Plan reads enrollments from origin/main, validates enrollments at Head,
// computes affected enabled workspaces still enrolled at Head from
// merge-base(Base, Head) to Head, and returns immediately when zero workspaces
// are affected and no existing plan comment is present.
//
// Example: run PR plans against a checkout with pull request #42 metadata.
//
//	err := service.Plan(ctx, terrakubequeue.PlanRequest{
//		Checkout: "./configs",
//		Base:     baseSHA,
//		Head:     headSHA,
//		Branch:   "feat/update-alpha",
//		PRNumber: 42,
//	})
//	fmt.Println(err) // <nil> when every affected workspace plan succeeds
func (service Service) Plan(ctx context.Context, request PlanRequest) error {
	baseSHA, headSHA, branch, err := validatePlanRequest(request)
	if err != nil {
		return err
	}

	loaded, err := readEnrollment(ctx, request.Checkout)
	if err != nil {
		return err
	}

	headLoaded, err := readEnrollmentAtCommit(ctx, request.Checkout, headSHA)
	if err != nil {
		return err
	}

	repository, err := service.resolveRepository()
	if err != nil {
		return err
	}

	github, err := newGitHubClient(service.deps.Environment, repository, service.deps.HTTPClient)
	if err != nil {
		return err
	}

	targets := enabledDirectTargets(loaded.targets)
	activeTargets := filterActiveHeadTargets(targets, enabledDirectTargets(headLoaded.targets))

	affected, err := findAffectedPRTargets(ctx, request.Checkout, activeTargets, baseSHA, headSHA)
	if err != nil {
		return err
	}

	comment, err := service.findPlanComment(ctx, github, request.PRNumber)
	if err != nil {
		return err
	}

	if len(affected) == 0 && !comment.previous {
		return service.finishEmptyPRPlan(ctx, comment, headSHA)
	}

	cfg, err := service.readPlanConfig(loaded.terrakube, repository)
	if err != nil {
		return err
	}

	if err := service.verifyPlanTargets(ctx, cfg, affected); err != nil {
		return err
	}

	prComment := fmt.Sprintf(prCommentFormat, request.PRNumber)

	existingByWorkspace, err := service.cancelSupersededPRPlans(
		ctx,
		cfg,
		targets,
		prComment,
		headSHA,
	)
	if err != nil {
		return err
	}

	if len(affected) == 0 {
		return service.finishEmptyPRPlan(ctx, comment, headSHA)
	}

	jobs, err := service.submitOrReusePRPlans(
		ctx,
		cfg,
		affected,
		existingByWorkspace,
		prComment,
		branch,
		headSHA,
	)
	if err != nil {
		return err
	}

	return service.publishAndFinishPRPlans(ctx, comment, cfg, headSHA, jobs)
}

func (service Service) finishEmptyPRPlan(
	ctx context.Context,
	comment *planComment,
	headSHA string,
) error {
	emptyBody := renderEmptyPlanComment(headSHA)
	if err := writeStepSummary(ctx, service.deps.Environment, emptyBody); err != nil {
		return err
	}

	if comment.id == 0 {
		return nil
	}

	return comment.publish(ctx, emptyBody)
}

func validatePlanRequest(request PlanRequest) (string, string, string, error) {
	baseSHA := canonicalCommit(request.Base)
	headSHA := canonicalCommit(request.Head)
	if baseSHA == "" || headSHA == "" {
		return "", "", "", errRevision
	}

	branch := strings.TrimSpace(request.Branch)
	if branch == "" {
		return "", "", "", errMissingBranch
	}

	if request.PRNumber <= 0 {
		return "", "", "", errInvalidPRNumber
	}

	return baseSHA, headSHA, branch, nil
}

func (service Service) resolveRepository() (string, error) {
	env := service.deps.Environment
	repository := resolveSetting(env(promotionRepositoryEnv), env(githubRepositoryEnv))
	if !repoName.MatchString(repository) || !validRepoPath(repository) {
		return "", errSubmitRepository
	}

	return repository, nil
}

func (service Service) readPlanConfig(
	fallback *TerrakubeConfig,
	repository string,
) (planConfig, error) {
	env := service.deps.Environment

	var fallbackAPIURL, fallbackOrgID, fallbackPlanTemplate, fallbackTemplate, fallbackDashboard string
	if fallback != nil {
		fallbackAPIURL = fallback.APIURL
		fallbackOrgID = fallback.OrganizationID
		fallbackPlanTemplate = fallback.PlanTemplateID
		fallbackTemplate = fallback.TemplateID
		fallbackDashboard = fallback.DashboardURL
	}

	cfg := planConfig{
		baseURL:         resolveSetting(env(apiURLEnv), fallbackAPIURL),
		organization:    resolveSetting(env(organizationIDEnv), fallbackOrgID),
		planTemplate:    resolveSetting(env(planTemplateIDEnv), fallbackPlanTemplate),
		defaultTemplate: resolveSetting(env(templateIDEnv), fallbackTemplate),
		dashboardURL:    strings.TrimSpace(resolveSetting(env(dashboardURLEnv), fallbackDashboard)),
		expectedOrigin:  githubHTTPSOrigin + repository,
	}

	if cfg.dashboardURL != "" && !validHTTPURL(cfg.dashboardURL) {
		return planConfig{}, errDashboardURL
	}

	probe := apiClient{
		BaseURL:      cfg.baseURL,
		Organization: cfg.organization,
		Workspace:    cfg.organization,
		Template:     cfg.planTemplate,
		Audience:     planAudience,
		Token:        service.deps.Token,
		Client:       service.deps.HTTPClient,
	}
	if err := probe.validate(); err != nil {
		return planConfig{}, err
	}

	return cfg, nil
}

func filterActiveHeadTargets(baseTargets []Target, headTargets []Target) []Target {
	headRootByWorkspace := make(map[string]string, len(headTargets))
	for _, entry := range headTargets {
		headRootByWorkspace[entry.WorkspaceID] = entry.Root
	}

	active := make([]Target, 0, len(baseTargets))
	for _, entry := range baseTargets {
		if root, ok := headRootByWorkspace[entry.WorkspaceID]; ok && root == entry.Root {
			active = append(active, entry)
		}
	}

	return active
}

func findAffectedPRTargets(
	ctx context.Context,
	checkout string,
	targets []Target,
	baseSHA string,
	headSHA string,
) ([]Target, error) {
	if len(targets) == 0 {
		return nil, nil
	}

	repo, err := gitSource{Directory: checkout}.repository()
	if err != nil {
		return nil, err
	}

	diffBase, err := resolveMergeBase(ctx, repo, baseSHA, headSHA)
	if err != nil {
		return nil, err
	}

	var affected []Target

	for _, entry := range targets {
		source := gitSource{Directory: checkout, Root: entry.Root, Shared: entry.Shared}
		changed, err := source.affectedInRepository(ctx, repo, diffBase, headSHA)
		if err != nil {
			return nil, err
		}

		if changed {
			affected = append(affected, entry)
		}
	}

	return affected, nil
}

func resolveMergeBase(
	ctx context.Context,
	repo *git.Repository,
	baseSHA string,
	headSHA string,
) (string, error) {
	baseCommit, err := repo.CommitObject(plumbing.NewHash(baseSHA))
	if err != nil {
		slog.ErrorContext(ctx, "read base commit", "base", baseSHA, "err", err)

		return "", fmt.Errorf("read base commit %s: %w", baseSHA, err)
	}

	headCommit, err := repo.CommitObject(plumbing.NewHash(headSHA))
	if err != nil {
		slog.ErrorContext(ctx, "read head commit", "head", headSHA, "err", err)

		return "", fmt.Errorf("read head commit %s: %w", headSHA, err)
	}

	bases, err := baseCommit.MergeBase(headCommit)
	if err != nil {
		slog.ErrorContext(ctx, "compute merge base", "base", baseSHA, "head", headSHA, "err", err)

		return "", fmt.Errorf("compute merge base of %s and %s: %w", baseSHA, headSHA, err)
	}

	if len(bases) > 0 {
		return bases[0].Hash.String(), nil
	}

	return baseSHA, nil
}

func (service Service) planAPIClient(cfg planConfig, workspaceID string) apiClient {
	return apiClient{
		BaseURL:      cfg.baseURL,
		Organization: cfg.organization,
		Workspace:    workspaceID,
		Template:     cfg.planTemplate,
		Audience:     planAudience,
		Token:        service.deps.Token,
		Client:       service.deps.HTTPClient,
	}
}

func (service Service) verifyPlanTargets(
	ctx context.Context,
	cfg planConfig,
	affected []Target,
) error {
	for _, entry := range affected {
		api := service.planAPIClient(cfg, entry.WorkspaceID)
		if err := api.verifyDirectWorkspace(
			ctx,
			cfg.expectedOrigin,
			cfg.defaultTemplate,
		); err != nil {
			slog.ErrorContext(
				ctx,
				"verify direct Terrakube workspace for plan",
				"workspace",
				entry.Name,
				"err",
				err,
			)

			return fmt.Errorf("verify workspace %s: %w", entry.Name, err)
		}
	}

	return nil
}

func (service Service) cancelSupersededPRPlans(
	ctx context.Context,
	cfg planConfig,
	targets []Target,
	prComment string,
	headSHA string,
) (map[string][]reconcile.Job, error) {
	existingByWorkspace := make(map[string][]reconcile.Job, len(targets))
	cancelledCount := 0

	for _, entry := range targets {
		api := service.planAPIClient(cfg, entry.WorkspaceID)

		jobs, err := api.lookupByComment(ctx, prComment)
		if err != nil {
			slog.ErrorContext(ctx, "lookup PR plan jobs", "workspace", entry.Name, "err", err)

			return nil, fmt.Errorf("lookup PR plan jobs for %s: %w", entry.Name, err)
		}

		existingByWorkspace[entry.WorkspaceID] = jobs

		for _, job := range jobs {
			if !isActiveStatus(job.Status) || strings.EqualFold(job.Commit, headSHA) {
				continue
			}

			if err := api.discardRun(ctx, job.ID); err != nil {
				slog.ErrorContext(
					ctx,
					"cancel superseded PR plan job",
					"workspace",
					entry.Name,
					"job",
					job.ID,
					"err",
					err,
				)

				return nil, fmt.Errorf(
					"cancel superseded PR plan job %s for %s: %w",
					job.ID,
					entry.Name,
					err,
				)
			}

			cancelledCount++
		}
	}

	if cancelledCount > 0 {
		slog.InfoContext(
			ctx,
			"cancelled superseded Terrakube PR plan jobs",
			"count",
			cancelledCount,
			"head_commit",
			headSHA,
		)
	}

	return existingByWorkspace, nil
}

func (service Service) submitOrReusePRPlans(
	ctx context.Context,
	cfg planConfig,
	affected []Target,
	existingByWorkspace map[string][]reconcile.Job,
	prComment string,
	branch string,
	headSHA string,
) ([]trackedJob, error) {
	jobs := make([]trackedJob, 0, len(affected))
	submittedCount := 0
	reusedCount := 0

	for _, entry := range affected {
		if existing, ok := selectReusablePlanJob(
			existingByWorkspace[entry.WorkspaceID],
			headSHA,
		); ok {
			reusedCount++

			jobs = append(
				jobs,
				trackedJob{
					workspaceName: entry.Name,
					workspaceID:   entry.WorkspaceID,
					jobID:         existing.ID,
					status:        existing.Status,
				},
			)

			continue
		}

		api := service.planAPIClient(cfg, entry.WorkspaceID)

		created, err := api.submitPlanJob(ctx, prComment, branch, headSHA)
		if err != nil {
			slog.ErrorContext(
				ctx,
				"submit Terrakube PR plan job",
				"workspace",
				entry.Name,
				"commit",
				headSHA,
				"err",
				err,
			)

			return nil, fmt.Errorf("submit plan job for %s at %s: %w", entry.Name, headSHA, err)
		}

		submittedCount++

		jobs = append(
			jobs,
			trackedJob{
				workspaceName: entry.Name,
				workspaceID:   entry.WorkspaceID,
				jobID:         created.ID,
				status:        created.Status,
			},
		)
	}

	slog.InfoContext(
		ctx,
		"prepared Terrakube PR plan jobs",
		"commit",
		headSHA,
		"submitted",
		submittedCount,
		"reused",
		reusedCount,
	)

	return jobs, nil
}

func selectReusablePlanJob(jobs []reconcile.Job, headSHA string) (reconcile.Job, bool) {
	var selected reconcile.Job

	var selectedNum uint64

	found := false

	for _, job := range jobs {
		if !strings.EqualFold(job.Commit, headSHA) || isFailureStatus(job.Status) {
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

func (service Service) publishAndFinishPRPlans(
	ctx context.Context,
	comment *planComment,
	cfg planConfig,
	headSHA string,
	jobs []trackedJob,
) error {
	polling := jobPolling{
		wait: service.deps.WaitPlan,
		progress: func() error {
			return comment.progress(ctx, cfg, headSHA, jobs)
		},
	}
	baseClient := service.planAPIClient(cfg, "")
	if err := service.pollTrackedJobs(
		ctx,
		baseClient,
		cfg.dashboardURL,
		jobs,
		polling,
	); err != nil {
		return err
	}

	for index := range jobs {
		api := service.planAPIClient(cfg, jobs[index].workspaceID)

		cleaned, err := fetchPlanStepOutput(ctx, api, jobs[index].jobID)
		if err != nil {
			slog.ErrorContext(
				ctx,
				"fetch plan output",
				"workspace",
				jobs[index].workspaceName,
				"job",
				jobs[index].jobID,
				"err",
				err,
			)

			return fmt.Errorf(
				"fetch plan output for %s (job %s): %w",
				jobs[index].workspaceName,
				jobs[index].jobID,
				err,
			)
		}

		jobs[index].counts = extractPlanCounts(jobs[index].status, cleaned)
		jobs[index].output = trimPlanOutput(cleaned)
	}

	result := failedJobsError(ctx, jobs)
	heading := planCommentHeading
	if result != nil {
		if link := service.deps.Environment("TERRAKUBE_PLAN_RUN_URL"); link != "" {
			heading += " [❌ Plan failed](" + link + ")"
		}
	} else {
		destroyErr, blocked := destructiveJobsError(ctx, comment, jobs)
		if blocked {
			result = destroyErr
			heading += " (Destroy requires `" + allowDestroyLabel + "` label)"
		} else if destroyErr != nil {
			return destroyErr
		}
	}

	finalBody := renderJobComment(
		planCommentMarker,
		heading,
		runKindPlan,
		headSHA,
		cfg.dashboardURL,
		cfg.organization,
		jobs,
		true,
	)
	if err := writeStepSummary(ctx, service.deps.Environment, finalBody); err != nil {
		return err
	}

	if err := comment.publish(ctx, finalBody); err != nil {
		return err
	}

	return result
}

type jobPolling struct {
	wait     func(context.Context) error
	progress func() error
}

func (service Service) pollTrackedJobs(
	ctx context.Context,
	baseClient apiClient,
	dashboardURL string,
	jobs []trackedJob,
	polling jobPolling,
) error {
	streamer := newJobStreamer(service.deps.Output)
	streamer.announceJobs(baseClient.Organization, dashboardURL, jobs)
	streamer.flushInitialJobs(ctx, baseClient, jobs)

	for {
		pendingCount, err := countPendingJobs(ctx, jobs)
		if err != nil {
			return err
		}

		if pendingCount == 0 {
			return nil
		}

		if polling.progress != nil {
			if err := polling.progress(); err != nil {
				return err
			}
		}

		if polling.wait == nil {
			return errMissingWait
		}

		if err := polling.wait(ctx); err != nil {
			slog.WarnContext(ctx, "wait for Terrakube jobs interrupted", "err", err)

			return fmt.Errorf("wait for Terrakube jobs: %w", err)
		}

		if err := service.pollActiveJobsOnce(ctx, baseClient, jobs, streamer); err != nil {
			return err
		}
	}
}

func (service Service) pollActiveJobsOnce(
	ctx context.Context,
	baseClient apiClient,
	jobs []trackedJob,
	streamer *jobStreamer,
) error {
	for index := range jobs {
		if isTerminalStatus(jobs[index].status) {
			continue
		}

		client := baseClient
		client.Workspace = jobs[index].workspaceID

		updated, err := client.getJob(ctx, jobs[index].jobID)
		if err != nil {
			slog.ErrorContext(
				ctx,
				"poll Terrakube job",
				"workspace",
				jobs[index].workspaceName,
				"job",
				jobs[index].jobID,
				"err",
				err,
			)

			return fmt.Errorf(
				"poll job %s for %s: %w",
				jobs[index].jobID,
				jobs[index].workspaceName,
				err,
			)
		}

		prevStatus := jobs[index].status
		jobs[index].status = updated.Status
		streamer.onJobPolled(ctx, client, jobs[index], prevStatus)
	}

	return nil
}

func countPendingJobs(ctx context.Context, jobs []trackedJob) (int, error) {
	pending := 0

	for _, job := range jobs {
		if isTerminalStatus(job.status) {
			continue
		}

		if !isActiveStatus(job.status) {
			slog.ErrorContext(
				ctx,
				"unexpected Terrakube job status",
				"workspace",
				job.workspaceName,
				"job",
				job.jobID,
				"status",
				job.status,
				"err",
				reconcile.ErrQueue,
			)

			return 0, fmt.Errorf(
				"%w: job %s for %s has unexpected status %q",
				reconcile.ErrQueue,
				job.jobID,
				job.workspaceName,
				job.status,
			)
		}

		pending++
	}

	return pending, nil
}

func failedJobsError(ctx context.Context, jobs []trackedJob) error {
	var failed []string

	for _, job := range jobs {
		if isFailureStatus(job.status) {
			failed = append(failed, job.failureSummary())
		}
	}

	if len(failed) == 0 {
		return nil
	}

	summary := strings.Join(failed, ", ")
	slog.ErrorContext(
		ctx,
		"Terrakube runs did not succeed",
		"failures",
		summary,
		"err",
		errTerrakubeRunFailed,
	)

	return fmt.Errorf("%w: %s", errTerrakubeRunFailed, summary)
}

func destructiveJobsError(
	ctx context.Context,
	comment *planComment,
	jobs []trackedJob,
) (error, bool) {
	var destructive []string

	for _, job := range jobs {
		if job.counts.hasCounts && job.counts.destroy > 0 {
			destructive = append(
				destructive,
				fmt.Sprintf("%s (-%d)", job.workspaceName, job.counts.destroy),
			)
		}
	}

	if len(destructive) == 0 {
		return nil, false
	}

	allowed, err := comment.github.hasLabel(ctx, comment.prNumber, allowDestroyLabel)
	if err != nil {
		return err, false
	}

	if allowed {
		return nil, false
	}

	summary := strings.Join(destructive, ", ")
	slog.WarnContext(
		ctx,
		"Terrakube plan destroys resources without allow-destroy label",
		"workspaces",
		summary,
		"err",
		errDestructivePlanBlocked,
	)

	return fmt.Errorf("%w: %s", errDestructivePlanBlocked, summary), true
}
