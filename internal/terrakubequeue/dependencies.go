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
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	maxDependencyHistoryScan = 200
	dispatchGracePolls       = 2
)

var (
	errUpstreamBlocked = errors.New("upstream Terrakube workspace did not succeed")
	errStateBlocked    = errors.New(
		"previous Terrakube apply failed while saving state; reconcile remote state before applying",
	)
)

type dependencyOutcome int

const (
	outcomeReady dependencyOutcome = iota
	outcomeWait
	outcomeFailed
	outcomeMissing
)

type dependencyGate struct {
	repo          *git.Repository
	cfg           submitConfig
	allTargets    map[string]Target
	github        *githubClient
	workflowFile  string
	currentRunID  int64
	statusTarget  *commitStatusReporter
	targetsByHead map[string][]Target
}

func newDependencyGate(
	repo *git.Repository,
	cfg submitConfig,
	targets []Target,
	ghClient *githubClient,
	env func(string) string,
	statusTarget *commitStatusReporter,
) *dependencyGate {
	byName := make(map[string]Target, len(targets))
	for _, entry := range targets {
		byName[entry.Name] = entry
	}

	workflowFile := resolveSetting(
		strings.TrimSpace(env(applyWorkflowEnv)),
		defaultApplyWorkflowFile,
	)
	runID, _ := strconv.ParseInt(strings.TrimSpace(env(githubRunIDEnv)), decimalBase, jobIDBitSize)

	return &dependencyGate{
		repo:          repo,
		cfg:           cfg,
		allTargets:    byName,
		github:        ghClient,
		workflowFile:  workflowFile,
		currentRunID:  runID,
		statusTarget:  statusTarget,
		targetsByHead: map[string][]Target{},
	}
}

func topologicalWaves(selected []Target) [][]Target {
	if len(selected) <= 1 {
		if len(selected) == 0 {
			return nil
		}

		return [][]Target{selected}
	}

	byName := make(map[string]Target, len(selected))
	for _, entry := range selected {
		byName[entry.Name] = entry
	}

	inDegree := make(map[string]int, len(selected))
	dependents := make(map[string][]string, len(selected))

	for _, entry := range selected {
		for _, dep := range entry.DependsOn {
			if _, ok := byName[dep]; !ok {
				continue
			}

			inDegree[entry.Name]++
			dependents[dep] = append(dependents[dep], entry.Name)
		}
	}

	remaining := make([]Target, len(selected))
	copy(remaining, selected)

	var waves [][]Target

	for len(remaining) > 0 {
		var wave, next []Target

		for _, entry := range remaining {
			if inDegree[entry.Name] == 0 {
				wave = append(wave, entry)
			} else {
				next = append(next, entry)
			}
		}

		if len(wave) == 0 {
			waves = append(waves, remaining)

			break
		}

		waves = append(waves, wave)
		for _, entry := range wave {
			for _, dependent := range dependents[entry.Name] {
				inDegree[dependent]--
			}
		}

		remaining = next
	}

	return waves
}

func (service Service) waitForWavePrerequisites(
	ctx context.Context,
	gate *dependencyGate,
	commitSHA string,
	wave []Target,
	enforceSameWorkspace bool,
) error {
	for _, entry := range wave {
		if enforceSameWorkspace {
			if err := service.waitForSameWorkspace(ctx, gate, commitSHA, entry); err != nil {
				return err
			}
		}

		for _, upstreamName := range entry.DependsOn {
			upstream, ok := gate.allTargets[upstreamName]
			if !ok {
				continue
			}

			if err := service.waitForUpstream(ctx, gate, commitSHA, entry, upstream); err != nil {
				return err
			}
		}
	}

	return nil
}

func (service Service) waitForSameWorkspace(
	ctx context.Context,
	gate *dependencyGate,
	commitSHA string,
	target Target,
) error {
	prevSHA, err := gate.latestAffectingBefore(ctx, commitSHA, target)
	if err != nil || prevSHA == "" {
		return err
	}

	grace := 0

	for {
		outcome, failedJob, err := service.evaluateWorkspaceCommit(ctx, gate, target, prevSHA)
		if err != nil {
			return err
		}

		switch outcome {
		case outcomeReady:
			return nil
		case outcomeFailed:
			return service.checkSameWorkspaceStateFailure(ctx, gate, target, prevSHA, failedJob)
		case outcomeWait:
			if err := service.sleepForGate(ctx, gate, commitSHA, target.Name, prevSHA); err != nil {
				return err
			}
		case outcomeMissing:
			pending, err := gate.isPendingWithinGrace(ctx, prevSHA, grace)
			if err != nil {
				return err
			}

			if !pending {
				return nil
			}

			grace++
			if err := service.sleepForGate(ctx, gate, commitSHA, target.Name, prevSHA); err != nil {
				return err
			}
		}
	}
}

func (service Service) checkSameWorkspaceStateFailure(
	ctx context.Context,
	gate *dependencyGate,
	target Target,
	prevSHA string,
	failedJob reconcile.Job,
) error {
	if failedJob.ID == "" {
		return nil
	}

	api := service.submitAPIClient(gate.cfg, target.WorkspaceID)
	hasStateErr, err := jobFailedSavingState(ctx, api, failedJob.ID)
	if err != nil {
		return err
	}

	if !hasStateErr {
		return nil
	}

	slog.ErrorContext(
		ctx,
		"blocked workspace due to prior state-write failure",
		"workspace",
		target.Name,
		"prior_commit",
		prevSHA,
		"job",
		failedJob.ID,
		"err",
		errStateBlocked,
	)

	return fmt.Errorf(
		"%w: %s job %s at %s",
		errStateBlocked,
		target.Name,
		failedJob.ID,
		shortSHA(prevSHA),
	)
}

func (service Service) waitForUpstream(
	ctx context.Context,
	gate *dependencyGate,
	commitSHA string,
	downstream Target,
	upstream Target,
) error {
	requiredSHA, err := gate.latestAffectingAtOrBefore(ctx, commitSHA, upstream)
	if err != nil || requiredSHA == "" {
		return err
	}

	newerSHA, err := gate.latestAffectingAfter(ctx, commitSHA, upstream)
	if err != nil {
		return err
	}

	grace := 0

	for {
		done, err := service.pollUpstreamOnce(
			ctx,
			gate,
			commitSHA,
			downstream,
			upstream,
			requiredSHA,
			newerSHA,
			&grace,
		)
		if err != nil {
			return err
		}

		if done {
			return nil
		}
	}
}

func (service Service) pollUpstreamOnce(
	ctx context.Context,
	gate *dependencyGate,
	commitSHA string,
	downstream Target,
	upstream Target,
	requiredSHA string,
	newerSHA string,
	grace *int,
) (bool, error) {
	outcome, _, err := service.evaluateWorkspaceCommit(ctx, gate, upstream, requiredSHA)
	if err != nil {
		return false, err
	}

	if outcome == outcomeReady {
		return true, nil
	}

	if outcome == outcomeWait {
		return false, service.sleepForGate(ctx, gate, commitSHA, upstream.Name, requiredSHA)
	}

	if outcome == outcomeMissing {
		pending, err := gate.isPendingWithinGrace(ctx, requiredSHA, *grace)
		if err != nil {
			return false, err
		}

		if pending {
			*grace++

			return false, service.sleepForGate(ctx, gate, commitSHA, upstream.Name, requiredSHA)
		}
	}

	if newerSHA != "" {
		resolved, waitNewer, err := service.checkNewerUpstreamFix(
			ctx,
			gate,
			commitSHA,
			upstream,
			newerSHA,
		)
		if err != nil {
			return false, err
		}

		if resolved || waitNewer {
			return resolved, nil
		}
	}

	blockingSHA := requiredSHA
	if newerSHA != "" {
		blockingSHA = newerSHA
	}

	slog.ErrorContext(
		ctx,
		"blocked downstream workspace due to upstream failure",
		"workspace",
		downstream.Name,
		"upstream",
		upstream.Name,
		"blocking_commit",
		blockingSHA,
		"err",
		errUpstreamBlocked,
	)

	return false, fmt.Errorf(
		"%w: %s waits for %s at %s",
		errUpstreamBlocked,
		downstream.Name,
		upstream.Name,
		shortSHA(blockingSHA),
	)
}

func (service Service) checkNewerUpstreamFix(
	ctx context.Context,
	gate *dependencyGate,
	commitSHA string,
	upstream Target,
	newerSHA string,
) (bool, bool, error) {
	outcome, _, err := service.evaluateWorkspaceCommit(ctx, gate, upstream, newerSHA)
	if err != nil {
		return false, false, err
	}

	if outcome == outcomeReady {
		return true, false, nil
	}

	if outcome == outcomeWait {
		if err := service.sleepForGate(ctx, gate, commitSHA, upstream.Name, newerSHA); err != nil {
			return false, false, err
		}

		return false, true, nil
	}

	return false, false, nil
}

func (service Service) sleepForGate(
	ctx context.Context,
	gate *dependencyGate,
	commitSHA string,
	waitingOn string,
	waitingSHA string,
) error {
	if service.deps.Wait == nil {
		return errMissingWait
	}

	msg := fmt.Sprintf("Waiting on %s at %s", waitingOn, shortSHA(waitingSHA))
	slog.InfoContext(
		ctx,
		"waiting for prerequisite Terrakube apply",
		"commit",
		commitSHA,
		"prerequisite",
		waitingOn,
		"prerequisite_commit",
		waitingSHA,
	)
	if err := gate.statusTarget.update(ctx, commitSHA, commitStatusPending, msg); err != nil {
		return err
	}

	return service.deps.Wait(ctx)
}

func (service Service) evaluateWorkspaceCommit(
	ctx context.Context,
	gate *dependencyGate,
	target Target,
	sha string,
) (dependencyOutcome, reconcile.Job, error) {
	api := service.submitAPIClient(gate.cfg, target.WorkspaceID)
	jobs, err := api.Lookup(ctx, sha)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"lookup prerequisite Terrakube job",
			"workspace",
			target.Name,
			"commit",
			sha,
			"err",
			err,
		)

		return outcomeMissing, reconcile.Job{}, fmt.Errorf(
			"lookup job for %s at %s: %w",
			target.Name,
			sha,
			err,
		)
	}

	outcome, latestFailed := classifyCommitJobs(jobs)
	if outcome != outcomeMissing {
		return outcome, latestFailed, nil
	}

	if gate.github != nil {
		active, err := gate.github.hasActiveWorkflowRun(
			ctx,
			gate.workflowFile,
			sha,
			gate.currentRunID,
		)
		if err != nil {
			return outcomeMissing, reconcile.Job{}, err
		}

		if active {
			return outcomeWait, reconcile.Job{}, nil
		}
	}

	return outcomeMissing, reconcile.Job{}, nil
}

func classifyCommitJobs(jobs []reconcile.Job) (dependencyOutcome, reconcile.Job) {
	var latestFailed reconcile.Job

	var latestFailedNum uint64

	hasActive := false
	hasFailed := false

	for _, job := range jobs {
		if job.Status == reconcile.StatusCompleted || job.Status == reconcile.StatusNoChanges {
			return outcomeReady, reconcile.Job{}
		}

		if isActiveStatus(job.Status) {
			hasActive = true

			continue
		}

		if isFailureStatus(job.Status) {
			num, err := strconv.ParseUint(job.ID, decimalBase, jobIDBitSize)
			if !hasFailed || (err == nil && num >= latestFailedNum) {
				latestFailed = job
				latestFailedNum = num
				hasFailed = true
			}
		}
	}

	if hasActive {
		return outcomeWait, reconcile.Job{}
	}

	if hasFailed {
		return outcomeFailed, latestFailed
	}

	return outcomeMissing, reconcile.Job{}
}

func (gate *dependencyGate) isPendingWithinGrace(
	ctx context.Context,
	sha string,
	graceAttempts int,
) (bool, error) {
	if gate.github == nil || !gate.statusTarget.enabled || graceAttempts >= dispatchGracePolls {
		return false, nil
	}

	return gate.github.commitStatusIsPending(ctx, sha)
}

func (gate *dependencyGate) latestAffectingBefore(
	ctx context.Context,
	commitSHA string,
	target Target,
) (string, error) {
	commit, err := gate.repo.CommitObject(plumbing.NewHash(commitSHA))
	if err != nil {
		slog.ErrorContext(
			ctx,
			"read commit for same-workspace history",
			"commit",
			commitSHA,
			"err",
			err,
		)

		return "", fmt.Errorf("read commit %s: %w", commitSHA, err)
	}

	if commit.NumParents() == 0 {
		return "", nil
	}

	parent, err := commit.Parent(0)
	if err != nil {
		slog.ErrorContext(ctx, "read first parent commit", "commit", commitSHA, "err", err)

		return "", fmt.Errorf("read first parent of %s: %w", commitSHA, err)
	}

	return gate.latestAffectingAtOrBefore(ctx, parent.Hash.String(), target)
}

func (gate *dependencyGate) latestAffectingAtOrBefore(
	ctx context.Context,
	startSHA string,
	target Target,
) (string, error) {
	cursor, err := gate.repo.CommitObject(plumbing.NewHash(startSHA))
	if err != nil {
		slog.ErrorContext(ctx, "read commit for dependency history", "commit", startSHA, "err", err)

		return "", fmt.Errorf("read commit %s: %w", startSHA, err)
	}

	for range maxDependencyHistoryScan {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(
				ctx,
				"dependency history scan cancelled",
				"commit",
				startSHA,
				"err",
				err,
			)

			return "", fmt.Errorf("scan workspace history: %w", err)
		}

		if cursor.NumParents() == 0 {
			return "", nil
		}

		parent, err := cursor.Parent(0)
		if err != nil {
			slog.ErrorContext(ctx, "read first parent commit", "commit", cursor.Hash, "err", err)

			return "", fmt.Errorf("read first parent of %s: %w", cursor.Hash, err)
		}

		affected, err := gate.stepAffectsTarget(
			ctx,
			commitStep{base: parent.Hash.String(), head: cursor.Hash.String()},
			target,
		)
		if err != nil {
			return "", err
		}

		if affected {
			return cursor.Hash.String(), nil
		}

		cursor = parent
	}

	return "", nil
}

func (gate *dependencyGate) latestAffectingAfter(
	ctx context.Context,
	afterSHA string,
	target Target,
) (string, error) {
	tip, err := commitAtRef(gate.repo, originMain)
	if err != nil {
		return "", err
	}

	cursor := tip

	for range maxDependencyHistoryScan {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(
				ctx,
				"newer dependency history scan cancelled",
				"commit",
				afterSHA,
				"err",
				err,
			)

			return "", fmt.Errorf("scan newer workspace history: %w", err)
		}

		if cursor.Hash.String() == afterSHA || cursor.NumParents() == 0 {
			return "", nil
		}

		parent, err := cursor.Parent(0)
		if err != nil {
			slog.ErrorContext(ctx, "read first parent commit", "commit", cursor.Hash, "err", err)

			return "", fmt.Errorf("read first parent of %s: %w", cursor.Hash, err)
		}

		affected, err := gate.stepAffectsTarget(
			ctx,
			commitStep{base: parent.Hash.String(), head: cursor.Hash.String()},
			target,
		)
		if err != nil {
			return "", err
		}

		if affected {
			return cursor.Hash.String(), nil
		}

		cursor = parent
	}

	return "", nil
}

func (gate *dependencyGate) stepAffectsTarget(
	ctx context.Context,
	step commitStep,
	target Target,
) (bool, error) {
	headTargets, err := gate.cachedTargetsAt(ctx, step.head)
	if err != nil {
		if errors.Is(err, object.ErrFileNotFound) {
			return false, nil
		}

		return false, err
	}

	headTarget, found := findTargetByWorkspaceID(headTargets, target.WorkspaceID)
	if !found || headTarget.Root != target.Root {
		return false, nil
	}

	baseTargets, err := gate.cachedTargetsAt(ctx, step.base)
	if err != nil && !errors.Is(err, object.ErrFileNotFound) {
		return false, err
	}

	baseTarget, hadBase := findTargetByWorkspaceID(baseTargets, target.WorkspaceID)
	if !hadBase || baseTarget.Root != headTarget.Root {
		return true, nil
	}

	source := gitSource{Root: headTarget.Root, Shared: headTarget.Shared}

	return source.affectedInRepository(ctx, gate.repo, step.base, step.head)
}

func (gate *dependencyGate) cachedTargetsAt(ctx context.Context, sha string) ([]Target, error) {
	if cached, ok := gate.targetsByHead[sha]; ok {
		return cached, nil
	}

	targets, err := targetsAt(ctx, gate.repo, sha)
	if err != nil {
		return nil, err
	}

	gate.targetsByHead[sha] = targets

	return targets, nil
}

func findTargetByWorkspaceID(entries []Target, workspaceID string) (Target, bool) {
	for _, entry := range entries {
		if entry.WorkspaceID == workspaceID {
			return entry, true
		}
	}

	return Target{}, false
}

func jobFailedSavingState(ctx context.Context, api apiClient, jobID string) (bool, error) {
	steps, err := api.listJobSteps(ctx, jobID)
	if err != nil {
		return false, err
	}

	applyStep, found := selectStepByName(steps, string(runKindApply))
	if !found {
		return false, nil
	}

	raw, err := api.readStepOutput(ctx, jobID, applyStep.ID)
	if err != nil {
		return false, err
	}

	return stateFailureNotice(reconcile.StatusFailed, stripANSI(raw)) != "", nil
}

func shortSHA(sha string) string {
	if len(sha) <= shortSHALength {
		return sha
	}

	return sha[:shortSHALength]
}
