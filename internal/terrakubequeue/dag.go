package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

type dagNodeState int

const (
	nodePending dagNodeState = iota
	nodeSubmitted
	nodeSucceeded
	nodeFailed
	nodeBlocked
)

type dagNode struct {
	report     *releaseReport
	target     Target
	state      dagNodeState
	job        trackedJob
	plan       trackedJob
	apply      trackedJob
	blockedErr error
}

type dagRunner struct {
	service              Service
	cfg                  submitConfig
	verified             map[string]bool
	gate                 *dependencyGate
	statusReporter       *commitStatusReporter
	headSHA              string
	commentPR            bool
	enforceSameWorkspace bool
	hasInCommitEdges     bool
	inCommit             map[string]bool
	nodeIndex            map[string]int
	nodes                []dagNode
	prTarget             applyPRCommentTarget
	baseClient           apiClient
	streamer             *jobStreamer
	started              time.Time
	mainPages            []string
	applyPages           []string
}

func (service Service) runCommitDAG(
	ctx context.Context,
	cfg submitConfig,
	selected []Target,
	verified map[string]bool,
	gate *dependencyGate,
	statusReporter *commitStatusReporter,
	headSHA string,
	commentPR bool,
) error {
	runner, err := service.newDAGRunner(
		ctx,
		cfg,
		selected,
		verified,
		gate,
		statusReporter,
		headSHA,
		commentPR,
	)
	if err != nil {
		return err
	}

	runner.startReports(ctx)
	if err := runner.execute(ctx); err != nil {
		runner.interruptReports(ctx)

		return err
	}

	return runner.finish(ctx)
}

func (service Service) newDAGRunner(
	ctx context.Context,
	cfg submitConfig,
	selected []Target,
	verified map[string]bool,
	gate *dependencyGate,
	statusReporter *commitStatusReporter,
	headSHA string,
	commentPR bool,
) (*dagRunner, error) {
	inCommit := make(map[string]bool, len(selected))
	nodeIndex := make(map[string]int, len(selected))
	nodes := make([]dagNode, len(selected))

	for index, entry := range selected {
		inCommit[entry.Name] = true
		nodeIndex[entry.Name] = index
		placeholder := trackedJob{
			workspaceName: entry.Name,
			workspaceID:   entry.WorkspaceID,
			status:        reconcile.StatusPending,
		}
		nodes[index] = dagNode{
			target: entry,
			state:  nodePending,
			job:    placeholder,
			plan:   placeholder,
			apply:  placeholder,
		}
	}

	hasEdges := false

	for _, entry := range selected {
		for _, dep := range entry.DependsOn {
			if inCommit[dep] {
				hasEdges = true
			}
		}
	}

	var prTarget applyPRCommentTarget
	if commentPR {
		var err error
		prTarget, err = service.prepareApplyPRComment(ctx, cfg, headSHA)
		if err != nil {
			return nil, err
		}
	}

	return &dagRunner{
		service:              service,
		cfg:                  cfg,
		verified:             verified,
		gate:                 gate,
		statusReporter:       statusReporter,
		headSHA:              headSHA,
		commentPR:            commentPR,
		enforceSameWorkspace: commentPR || service.deps.Wait != nil,
		hasInCommitEdges:     hasEdges,
		inCommit:             inCommit,
		nodeIndex:            nodeIndex,
		nodes:                nodes,
		prTarget:             prTarget,
		baseClient:           service.submitAPIClient(cfg, ""),
		streamer:             newJobStreamer(service.deps.Output),
		started:              time.Now(),
	}, nil
}

func (runner *dagRunner) execute(ctx context.Context) error {
	for {
		runner.propagateBlockedNodes()

		ready := runner.readyNodeIndices()
		for _, index := range ready {
			if err := runner.processReadyNode(ctx, index); err != nil {
				return err
			}
		}

		if err := runner.refreshSubmittedSteps(ctx); err != nil {
			return err
		}

		activeCount, err := runner.countActiveNodes(ctx)
		if err != nil {
			return err
		}

		runner.propagateBlockedNodes()
		pendingCount := runner.countPendingNodes()
		if activeCount == 0 && pendingCount == 0 {
			return nil
		}

		if !runner.commentPR && !runner.hasInCommitEdges && pendingCount == 0 &&
			!runner.hasReports() {
			return nil
		}

		if activeCount == 0 {
			// Remaining pending nodes are blocked by an unresolvable dependency state.
			return nil
		}

		if runner.commentPR {
			if err := runner.publishComments(ctx, false); err != nil {
				return err
			}
		}

		if err := runner.pollActiveOnce(ctx); err != nil {
			return err
		}
	}
}

func (runner *dagRunner) propagateBlockedNodes() {
	changed := true
	for changed {
		changed = false

		for index := range runner.nodes {
			if runner.nodes[index].state != nodePending {
				continue
			}

			blocker, isBlocked := runner.failedInCommitDependency(runner.nodes[index].target)
			if !isBlocked {
				continue
			}

			parent := runner.nodes[runner.nodeIndex[blocker]].job
			reason := parent.blockedReason
			if reason == "" {
				reason = fmt.Sprintf(
					"%s. Run #%s %s. Inspect the logs before queuing a new apply for %s on the latest main commit",
					blocker,
					parent.jobID,
					parent.status,
					blocker,
				)
			}

			reason = runner.nodes[index].target.Name + " waits for " + reason
			runner.markBlocked(index, reason, fmt.Errorf("%s. %w", reason, errUpstreamBlocked))
			changed = true
		}
	}
}

func (runner *dagRunner) failedInCommitDependency(entry Target) (string, bool) {
	for _, dep := range entry.DependsOn {
		depIdx, ok := runner.nodeIndex[dep]
		if !ok {
			continue
		}

		depState := runner.nodes[depIdx].state
		if depState == nodeFailed || depState == nodeBlocked {
			return dep, true
		}
	}

	return "", false
}

func (runner *dagRunner) readyNodeIndices() []int {
	var ready []int

	for index := range runner.nodes {
		if runner.nodes[index].state != nodePending {
			continue
		}

		if runner.allInCommitDepsSucceeded(runner.nodes[index].target) {
			ready = append(ready, index)
		}
	}

	return ready
}

func (runner *dagRunner) allInCommitDepsSucceeded(entry Target) bool {
	for _, dep := range entry.DependsOn {
		depIdx, ok := runner.nodeIndex[dep]
		if !ok {
			continue
		}

		if runner.nodes[depIdx].state != nodeSucceeded {
			return false
		}
	}

	return true
}

func (runner *dagRunner) processReadyNode(ctx context.Context, index int) error {
	entry := runner.nodes[index].target

	newerSHA, superseded, err := runner.service.completedAffectingAfter(
		ctx,
		runner.gate,
		runner.headSHA,
		entry,
	)
	if err != nil {
		return err
	}

	if superseded {
		slog.InfoContext(
			ctx,
			"skipping workspace superseded by newer completed commit",
			"workspace",
			entry.Name,
			"commit",
			runner.headSHA,
			"superseded_by",
			newerSHA,
		)

		skippedJob := trackedJob{
			workspaceName: entry.Name,
			workspaceID:   entry.WorkspaceID,
			skipped:       true,
			supersededBy:  newerSHA,
		}
		runner.nodes[index].state = nodeSucceeded
		runner.nodes[index].job = skippedJob
		runner.nodes[index].plan = skippedJob
		runner.nodes[index].apply = skippedJob
		runner.publishReport(ctx, index)

		return nil
	}

	if err := runner.service.waitForNodePrerequisites(
		ctx,
		runner.gate,
		runner.headSHA,
		entry,
		runner.inCommit,
		runner.enforceSameWorkspace,
	); err != nil {
		if errors.Is(err, errUpstreamBlocked) || errors.Is(err, errStateBlocked) {
			runner.markBlocked(index, err.Error(), err)

			return nil
		}

		return err
	}

	if err := runner.statusReporter.update(
		ctx,
		runner.headSHA,
		commitStatusPending,
		statusRunningText,
	); err != nil {
		return err
	}

	job, err := runner.service.submitWorkspaceCommit(
		ctx,
		runner.cfg,
		entry,
		runner.verified,
		runner.headSHA,
	)
	if err != nil {
		return err
	}

	runner.recordSubmittedJob(ctx, index, job)

	return nil
}

func (runner *dagRunner) recordSubmittedJob(ctx context.Context, index int, job trackedJob) {
	job.diagnostics.observe(job.status, time.Now())
	runner.nodes[index].job = job
	runner.nodes[index].plan = trackedJob{
		workspaceName: job.workspaceName,
		workspaceID:   job.workspaceID,
		jobID:         job.jobID,
		status:        reconcile.StatusPending,
	}
	runner.nodes[index].apply = runner.nodes[index].plan

	runner.streamer.announceJobs(
		runner.cfg.organization,
		runner.cfg.dashboardURL,
		[]trackedJob{job},
	)
	runner.streamer.flushInitialJobs(ctx, runner.baseClient, []trackedJob{job})

	if isTerminalStatus(job.status) {
		runner.nodes[index].state = terminalNodeState(job.status)
	} else {
		runner.nodes[index].state = nodeSubmitted
	}

	runner.publishReport(ctx, index)
}

func (runner *dagRunner) markBlocked(index int, reason string, err error) {
	entry := runner.nodes[index].target
	blockedJob := trackedJob{
		workspaceName: entry.Name,
		workspaceID:   entry.WorkspaceID,
		blockedReason: reason,
	}
	runner.nodes[index].state = nodeBlocked
	runner.nodes[index].blockedErr = err
	runner.nodes[index].job = blockedJob
	runner.nodes[index].plan = blockedJob
	runner.nodes[index].apply = blockedJob
}

func (runner *dagRunner) refreshSubmittedSteps(ctx context.Context) error {
	if !runner.commentPR {
		return nil
	}

	jobs, plans, applies := runner.snapshotTracked()
	polling := jobPolling{
		plans:   plans,
		applies: applies,
	}
	if err := polling.refresh(ctx, runner.baseClient, runner.streamer, jobs); err != nil {
		return err
	}

	for index := range runner.nodes {
		runner.nodes[index].job = jobs[index]
		runner.nodes[index].plan = plans[index]
		runner.nodes[index].apply = applies[index]
	}

	return nil
}

func (runner *dagRunner) pollActiveOnce(ctx context.Context) error {
	if runner.service.deps.Wait == nil {
		return errMissingWait
	}

	if err := runner.service.deps.Wait(ctx); err != nil {
		slog.WarnContext(ctx, "wait for Terrakube jobs interrupted", "err", err)

		return fmt.Errorf("wait for Terrakube jobs: %w", err)
	}

	jobs := make([]trackedJob, len(runner.nodes))
	for index := range runner.nodes {
		jobs[index] = runner.nodes[index].job
	}

	if err := runner.service.pollActiveJobsOnce(
		ctx,
		runner.baseClient,
		jobs,
		runner.streamer,
	); err != nil {
		return err
	}

	for index := range runner.nodes {
		runner.nodes[index].job = jobs[index]
		if runner.nodes[index].state == nodeSubmitted && isTerminalStatus(jobs[index].status) {
			runner.nodes[index].state = terminalNodeState(jobs[index].status)
		}

		runner.publishReport(ctx, index)
	}

	runner.streamer.reportWaiting(jobs, time.Since(runner.started))

	return nil
}

func (runner *dagRunner) countActiveNodes(ctx context.Context) (int, error) {
	jobs := make([]trackedJob, 0, len(runner.nodes))
	for index := range runner.nodes {
		if runner.nodes[index].state == nodeSubmitted {
			jobs = append(jobs, runner.nodes[index].job)
		}
	}

	return countPendingJobs(ctx, jobs)
}

func (runner *dagRunner) countPendingNodes() int {
	count := 0

	for index := range runner.nodes {
		if runner.nodes[index].state == nodePending {
			count++
		}
	}

	return count
}

func (runner *dagRunner) snapshotTracked() ([]trackedJob, []trackedJob, []trackedJob) {
	count := len(runner.nodes)
	jobs := make([]trackedJob, count)
	plans := make([]trackedJob, count)
	applies := make([]trackedJob, count)

	for index := range runner.nodes {
		jobs[index] = runner.nodes[index].job
		plans[index] = runner.nodes[index].plan
		applies[index] = runner.nodes[index].apply
	}

	return jobs, plans, applies
}

func (runner *dagRunner) publishComments(ctx context.Context, final bool) error {
	_, plans, applies := runner.snapshotTracked()
	runner.prTarget.mainPlan.series.deferCleanup = !final
	runner.prTarget.apply.series.deferCleanup = !final

	var err error
	runner.mainPages, err = renderJobComment(
		mainPlanMarker,
		mainPlanHeading,
		runKindPlan,
		runner.headSHA,
		runner.cfg.dashboardURL,
		runner.cfg.organization,
		plans,
	)
	if err != nil {
		return err
	}

	runner.applyPages, err = renderJobComment(
		applyCommentMarker,
		applyCommentHeading,
		runKindApply,
		runner.headSHA,
		runner.cfg.dashboardURL,
		runner.cfg.organization,
		applies,
	)
	if err != nil {
		return err
	}

	if err := runner.prTarget.publish(
		ctx,
		&runner.prTarget.mainPlan,
		mainPlanMarker,
		runner.mainPages,
	); err != nil {
		return err
	}

	return runner.prTarget.publish(
		ctx,
		&runner.prTarget.apply,
		applyCommentMarker,
		runner.applyPages,
	)
}

func (runner *dagRunner) finish(ctx context.Context) error {
	for index := range runner.nodes {
		runner.publishReport(ctx, index)
	}

	jobs, _, _ := runner.snapshotTracked()

	if runner.commentPR {
		if err := runner.refreshSubmittedSteps(ctx); err != nil {
			return err
		}

		jobs, _, _ = runner.snapshotTracked()
		runner.service.annotateStateFailures(runner.cfg, jobs)

		for index := range runner.nodes {
			runner.nodes[index].job.stateFailure = jobs[index].stateFailure
			if jobs[index].stateFailure != "" {
				runner.nodes[index].apply.stateFailure = jobs[index].stateFailure
			}
		}

		publishErr := runner.publishComments(ctx, true)
		summary := strings.Join(runner.mainPages, "\n") + "\n" +
			strings.Join(runner.applyPages, "\n")
		summaryErr := writeStepSummary(ctx, runner.service.deps.Environment, summary)

		if publishErr != nil {
			return publishErr
		}

		if summaryErr != nil {
			return summaryErr
		}
	}

	return runner.collectOutcomeError(ctx, jobs)
}

func (runner *dagRunner) collectOutcomeError(ctx context.Context, jobs []trackedJob) error {
	var errs []error

	var failedWorkspaces []retryWorkspace

	for _, job := range jobs {
		if isFailureStatus(job.status) {
			failedWorkspaces = append(
				failedWorkspaces,
				retryWorkspace{
					name: job.workspaceName,
					id:   job.workspaceID,
				},
			)
		}
	}

	if len(failedWorkspaces) > 0 {
		runner.streamer.announceRetryWorkspaces(
			runner.cfg.organization,
			runner.cfg.dashboardURL,
			failedWorkspaces,
		)
	}

	if runErr := failedApplyJobsError(ctx, runner.cfg, jobs); runErr != nil {
		errs = append(errs, runErr)
	}

	for index := range runner.nodes {
		if runner.nodes[index].state == nodeBlocked && runner.nodes[index].blockedErr != nil {
			errs = append(errs, runner.nodes[index].blockedErr)
		}
	}

	if len(errs) == 0 {
		return nil
	}

	joined := errors.Join(errs...)
	slog.ErrorContext(ctx, "Terrakube commit DAG completed with errors", "err", joined)

	return joined
}

func failedApplyJobsError(ctx context.Context, cfg submitConfig, jobs []trackedJob) error {
	var failed []string

	for _, job := range jobs {
		if !isFailureStatus(job.status) {
			continue
		}

		entry := job.failureSummary()
		if wsURL := formatWorkspaceURL(
			cfg.dashboardURL,
			cfg.organization,
			job.workspaceID,
		); wsURL != "" {
			entry += " (" + wsURL + ")"
		}

		failed = append(failed, entry)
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

	return fmt.Errorf(
		"%w: %s; start a new apply directly in Terrakube on the latest main commit",
		errTerrakubeRunFailed,
		summary,
	)
}

func terminalNodeState(status reconcile.Status) dagNodeState {
	if isFailureStatus(status) {
		return nodeFailed
	}

	return nodeSucceeded
}
