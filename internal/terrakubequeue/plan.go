package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

const (
	prCommentFormat           = "pr-%d"
	allowDestroyLabel         = "allow-destroy"
	minCoupledDestroyingCount = 2
)

var (
	errManualMaintenance = errors.New(
		"complete operator maintenance and remove the maintenance label before merging",
	)
	errMissingBranch          = errors.New("pull request head branch is required")
	errInvalidPRNumber        = errors.New("pull request number must be a positive integer")
	errMissingWait            = errors.New("polling wait function is required")
	errTerrakubeRunFailed     = errors.New("one or more Terrakube runs did not succeed")
	errPolicyApprovalRequired = errors.New(
		"one or more Terrakube plans are waiting for policy override approval",
	)
	errDestructivePlanBlocked = errors.New(
		"plan destroys resources without the allow-destroy label",
	)
	errCoupledDestroyBlocked = errors.New(
		"plan destroys resources in both upstream and downstream workspaces; split teardown into separate pull requests",
	)
)

// PlanRequest specifies the checkout and pull request metadata needed to run
// Terrakube plan-only jobs and update the sticky plan comment.
type PlanRequest struct {
	Checkout       string
	Base           string
	Head           string
	Branch         string
	PRNumber       int
	Action         string
	Label          string
	HeadRepository string
}

type planConfig struct {
	reviewed               bool
	baseURL                string
	organization           string
	planTemplate           string
	defaultTemplate        string
	dashboardURL           string
	expectedOrigin         string
	baseBranch             string
	compactComments        bool
	manualMaintenanceLabel string
}

// Plan runs plan-only jobs and updates the pull request comment.
//
// Plan reads enrollments from origin/main and validates them at Head.
// It compares Head with the merge base to find affected workspaces that
// remain active at Head. It reuses eligible jobs for the current commit
// and lets jobs for earlier commits finish.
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
	err := service.runPlan(ctx, request)
	if err == nil || ctx.Err() != nil || service.deps.Environment(planOwnerEnv) == "" {
		return err
	}

	reportErr := service.reportPlanError(ctx, request, err)
	if reportErr != nil && !errors.Is(reportErr, errPlanSuperseded) {
		slog.ErrorContext(ctx, "report plan failure", "err", reportErr)
	}

	return err
}

func (service Service) runPlan(ctx context.Context, request PlanRequest) error {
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

	if request.HeadRepository != "" && !strings.EqualFold(request.HeadRepository, repository) {
		slog.InfoContext(
			ctx,
			"skip pull request plan for fork",
			"pr",
			request.PRNumber,
			"head_repository",
			request.HeadRepository,
		)

		return nil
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

	if len(affected) == 0 {
		return service.finishEmptyPRPlan(ctx, comment, headSHA)
	}

	cfg, err := service.readPlanConfig(loaded.terrakube, repository)
	if err != nil {
		return err
	}

	if err := service.applyReviewedPlanTemplate(ctx, github, request, &cfg); err != nil {
		return err
	}

	if err := service.verifyPlanTargets(ctx, cfg, affected); err != nil {
		return err
	}

	prComment := fmt.Sprintf(prCommentFormat, request.PRNumber)

	existingByWorkspace, err := service.lookupPRPlans(ctx, cfg, affected, prComment)
	if err != nil {
		return err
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

	return service.publishAndFinishPRPlans(ctx, comment, cfg, headSHA, headLoaded.targets, jobs)
}

func (service Service) finishEmptyPRPlan(
	ctx context.Context,
	comment *planComment,
	headSHA string,
) error {
	emptyBody, err := renderEmptyPlanComment(headSHA)
	if err != nil {
		return err
	}

	if err := writeStepSummary(ctx, service.deps.Environment, emptyBody); err != nil {
		return err
	}

	if comment.id == 0 {
		return nil
	}

	return comment.publish(ctx, []string{emptyBody})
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
		baseBranch:      strings.TrimSpace(env("GITHUB_BASE_REF")),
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

	headTree, err := commitTree(repo, headSHA)
	if err != nil {
		return nil, err
	}

	var affected []Target

	for _, entry := range targets {
		if err := validateTargetInputs(ctx, headTree, entry); err != nil {
			return nil, err
		}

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

func (service Service) lookupPRPlans(
	ctx context.Context,
	cfg planConfig,
	targets []Target,
	prComment string,
) (map[string][]reconcile.Job, error) {
	existingByWorkspace := make(map[string][]reconcile.Job, len(targets))

	for _, entry := range targets {
		api := service.planAPIClient(cfg, entry.WorkspaceID)

		jobs, err := api.lookupByComment(ctx, prComment)
		if err != nil {
			slog.ErrorContext(ctx, "lookup PR plan jobs", "workspace", entry.Name, "err", err)

			return nil, fmt.Errorf("lookup PR plan jobs for %s: %w", entry.Name, err)
		}

		existingByWorkspace[entry.WorkspaceID] = jobs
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
	headTargets []Target,
	jobs []trackedJob,
) error {
	planChecks, err := service.shouldPublishPlanChecks()
	if err != nil {
		return err
	}

	cfg.compactComments = planChecks

	checks := newPlanCheckPublisher(comment.github, comment.prNumber, headSHA, cfg, planChecks)
	if err := checks.syncProgress(ctx, jobs); err != nil {
		return err
	}

	polling := jobPolling{
		wait:  service.deps.WaitPlan,
		plans: jobs,
		progress: func() error {
			if err := checks.syncProgress(ctx, jobs); err != nil {
				return err
			}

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

	heading, gates, result, err := service.evaluatePlanOutcome(ctx, comment, cfg, headTargets, jobs)
	if err != nil {
		return err
	}

	if gates.maintenanceRequired {
		cfg.manualMaintenanceLabel = service.deps.Environment("TERRAKUBE_MAINTENANCE_LABEL")
	}

	if err := checks.finish(ctx, jobs, gates); err != nil {
		return err
	}

	pages, err := renderPlanResults(
		heading,
		headSHA,
		cfg,
		jobs,
		gates.destroyBlocked,
		gates.coupledPairs,
	)
	if err != nil {
		return err
	}

	if err := writeStepSummary(
		ctx,
		service.deps.Environment,
		strings.Join(pages, "\n"),
	); err != nil {
		return err
	}

	if err := comment.publish(ctx, pages); err != nil {
		return err
	}

	return result
}

func (service Service) evaluatePlanOutcome(
	ctx context.Context,
	comment *planComment,
	cfg planConfig,
	headTargets []Target,
	jobs []trackedJob,
) (string, planGateState, error, error) {
	result := errors.Join(failedJobsError(ctx, jobs), waitingApprovalJobsError(ctx, cfg, jobs))
	var gates planGateState
	heading := planCommentHeading
	if result == nil {
		var gateErr error
		var fatalErr error
		gates.coupledPairs, gates.destroyBlocked, gateErr, fatalErr = evaluatePlanGates(
			ctx,
			comment,
			headTargets,
			jobs,
		)
		if fatalErr != nil {
			return "", planGateState{}, nil, fatalErr
		}

		result = gateErr
	} else if link := service.deps.Environment(planRunURLEnv); link != "" {
		failure, err := renderTemplate("failedPlan", link)
		if err != nil {
			return "", planGateState{}, nil, err
		}

		heading += failure
	}

	if label := service.deps.Environment("TERRAKUBE_MAINTENANCE_LABEL"); label != "" {
		manual, labelErr := comment.github.hasLabel(ctx, comment.prNumber, label)
		if labelErr != nil {
			return "", planGateState{}, nil, labelErr
		}

		if manual {
			gates.maintenanceRequired = true
			heading += " (operator maintenance required)"
			result = errors.Join(result, errManualMaintenance)
		}
	}

	return heading, gates, result, nil
}

func evaluatePlanGates(
	ctx context.Context,
	comment *planComment,
	headTargets []Target,
	jobs []trackedJob,
) ([]coupledDestroyPair, bool, error, error) {
	coupledPairs, coupledErr := coupledDestroyError(ctx, headTargets, jobs)
	destroyErr, destroyBlocked := destructiveJobsError(ctx, comment, jobs)

	switch {
	case coupledErr != nil && destroyBlocked:
		combined := errors.Join(coupledErr, destroyErr)
		slog.WarnContext(ctx, "Terrakube plan blocked by multiple gates", "err", combined)

		return coupledPairs, destroyBlocked, combined, nil
	case coupledErr != nil:
		return coupledPairs, destroyBlocked, coupledErr, nil
	case destroyBlocked:
		return coupledPairs, destroyBlocked, destroyErr, nil
	case destroyErr != nil:
		return nil, false, nil, destroyErr
	default:
		return nil, false, nil, nil
	}
}

type jobPolling struct {
	plans, applies []trackedJob
	wait           func(context.Context) error
	progress       func() error
}

func (service Service) pollTrackedJobs(
	ctx context.Context,
	baseClient apiClient,
	dashboardURL string,
	jobs []trackedJob,
	polling jobPolling,
) error {
	streamer := newJobStreamer(service.deps.Output)
	started := time.Now()

	for i := range jobs {
		jobs[i].diagnostics.observe(jobs[i].status, started)
	}

	streamer.announceJobs(baseClient.Organization, dashboardURL, jobs)
	streamer.flushInitialJobs(ctx, baseClient, jobs)
	planOnly := polling.applies == nil

	for {
		pendingCount, err := countPendingJobsForMode(ctx, jobs, planOnly)
		if err != nil {
			return err
		}

		if err := polling.refresh(ctx, baseClient, streamer, jobs); err != nil {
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

		if err := service.pollActiveJobsOnceForMode(
			ctx,
			baseClient,
			jobs,
			streamer,
			planOnly,
		); err != nil {
			return err
		}

		streamer.reportWaiting(jobs, time.Since(started))
	}
}

func (service Service) pollActiveJobsOnce(
	ctx context.Context,
	baseClient apiClient,
	jobs []trackedJob,
	streamer *jobStreamer,
) error {
	return service.pollActiveJobsOnceForMode(ctx, baseClient, jobs, streamer, false)
}

func (service Service) pollActiveJobsOnceForMode(
	ctx context.Context,
	baseClient apiClient,
	jobs []trackedJob,
	streamer *jobStreamer,
	planOnly bool,
) error {
	for index := range jobs {
		if jobs[index].jobID == "" || isSettledForMode(jobs[index].status, planOnly) {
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
		jobs[index].diagnostics.record(updated, time.Now())
		streamer.onJobPolled(ctx, client, jobs[index], prevStatus)
	}

	return nil
}

func countPendingJobs(ctx context.Context, jobs []trackedJob) (int, error) {
	return countPendingJobsForMode(ctx, jobs, false)
}

func countPendingJobsForMode(ctx context.Context, jobs []trackedJob, planOnly bool) (int, error) {
	pending := 0

	for _, job := range jobs {
		if job.jobID == "" || isSettledForMode(job.status, planOnly) {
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

func isSettledForMode(status reconcile.Status, planOnly bool) bool {
	if planOnly {
		return isPlanSettledStatus(status)
	}

	return isTerminalStatus(status)
}

func waitingApprovalJobsError(ctx context.Context, cfg planConfig, jobs []trackedJob) error {
	var waiting []string

	for _, job := range jobs {
		if job.status != reconcile.StatusWaitingApproval {
			continue
		}

		entry := job.failureSummary()
		if runURL := formatRunURL(
			cfg.dashboardURL,
			cfg.organization,
			job.workspaceID,
			job.jobID,
		); runURL != "" {
			entry += " (" + runURL + ")"
		}

		waiting = append(waiting, entry)
	}

	if len(waiting) == 0 {
		return nil
	}

	summary := strings.Join(waiting, ", ")
	slog.WarnContext(
		ctx,
		"Terrakube plan paused for policy override approval",
		"workspaces",
		summary,
		"err",
		errPolicyApprovalRequired,
	)

	return fmt.Errorf("%w: %s", errPolicyApprovalRequired, summary)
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

type coupledDestroyPair struct {
	downstream string
	upstream   string
}

func coupledDestroyError(
	ctx context.Context,
	targets []Target,
	jobs []trackedJob,
) ([]coupledDestroyPair, error) {
	destroying := make(map[string]bool)

	for _, job := range jobs {
		if job.counts.hasCounts && job.counts.destroy > 0 {
			destroying[job.workspaceName] = true
		}
	}

	if len(destroying) < minCoupledDestroyingCount {
		return nil, nil
	}

	byName := make(map[string]Target, len(targets))
	for _, target := range targets {
		byName[target.Name] = target
	}

	var pairs []coupledDestroyPair

	for _, downstream := range slices.Sorted(maps.Keys(destroying)) {
		ancestors := transitiveUpstreams(downstream, byName)
		for _, upstream := range slices.Sorted(maps.Keys(ancestors)) {
			if destroying[upstream] {
				pairs = append(
					pairs,
					coupledDestroyPair{downstream: downstream, upstream: upstream},
				)
			}
		}
	}

	if len(pairs) == 0 {
		return nil, nil
	}

	labels := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		labels = append(labels, pair.downstream+" -> "+pair.upstream)
	}

	summary := strings.Join(labels, ", ")
	slog.WarnContext(
		ctx,
		"Terrakube plan destroys coupled upstream and downstream workspaces",
		"pairs",
		summary,
		"err",
		errCoupledDestroyBlocked,
	)

	return pairs, fmt.Errorf("%w: %s", errCoupledDestroyBlocked, summary)
}

func transitiveUpstreams(start string, byName map[string]Target) map[string]bool {
	visited := map[string]bool{}
	queue := slices.Clone(byName[start].DependsOn)

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if visited[current] {
			continue
		}

		visited[current] = true
		queue = append(queue, byName[current].DependsOn...)
	}

	return visited
}
