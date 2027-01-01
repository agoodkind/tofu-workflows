package terrakubequeue

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const policyStepKeyword = "policy"

func (polling jobPolling) refresh(
	ctx context.Context,
	client apiClient,
	stream *jobStreamer,
	jobs []trackedJob,
) error {
	if polling.plans == nil {
		return nil
	}

	for index, job := range jobs {
		if job.jobID == "" || job.status == reconcile.StatusPending ||
			job.status == reconcile.StatusQueue {
			continue
		}

		client.Workspace = job.workspaceID
		steps, ok := stream.steps[job.jobID]
		if !ok {
			var err error

			steps, err = client.listJobSteps(ctx, job.jobID)
			if err != nil {
				slog.ErrorContext(ctx, "list Terrakube steps", "job", job.jobID, "err", err)

				return fmt.Errorf("list steps for %s job %s: %w", job.workspaceName, job.jobID, err)
			}

			stream.steps[job.jobID] = steps
		}

		plan := &polling.plans[index]
		if polling.applies == nil && !isPlanSettledStatus(job.status) {
			continue
		}

		if err := stream.updateStep(ctx, client, steps, job, plan, runKindPlan); err != nil {
			return err
		}

		if polling.applies == nil {
			plan.status = job.status

			continue
		}

		apply := &polling.applies[index]
		if err := stream.updateStep(ctx, client, steps, job, apply, runKindApply); err != nil {
			return err
		}

		emptyPlan := plan.counts.hasCounts && !plan.counts.hasChanges() &&
			!isFailureStatus(plan.status)
		if apply.skipped && (job.status == reconcile.StatusNoChanges || emptyPlan) {
			apply.status = reconcile.StatusNoChanges
			apply.skipped = false
		}

		jobs[index].stateFailure = apply.stateFailure
	}

	return nil
}

func (stream *jobStreamer) updateStep(
	ctx context.Context,
	client apiClient,
	steps []jobStep,
	job trackedJob,
	row *trackedJob,
	kind runKind,
) error {
	row.diagnostics = job.diagnostics
	row.diagnostics.steps = stepStatuses(steps)
	if row.output != "" {
		return nil
	}

	step, found := selectStepByName(steps, string(kind))
	if !found || strings.EqualFold(step.Status, stepStatusNotExecuted) ||
		strings.EqualFold(step.Status, stepStatusPending) {
		if isTerminalStatus(job.status) {
			row.skipped = kind == runKindApply
			row.status = job.status
		}

		return nil
	}

	settled := isTerminalStatus(job.status) ||
		(kind == runKindPlan && job.status == reconcile.StatusWaitingApproval)
	if !isStepDone(step, settled) {
		row.status = reconcile.StatusRunning

		return nil
	}

	row.status = job.status
	switch strings.ToLower(step.Status) {
	case stepStatusCompleted:
		if job.status != reconcile.StatusNoChanges {
			row.status = reconcile.StatusCompleted
		}
	case stepStatusFailed:
		row.status = reconcile.StatusFailed
	}

	key := job.jobID + stepKeySeparator + step.ID
	cleaned, ok := stream.finished[key]
	if !ok {
		raw, err := client.readStepOutput(ctx, job.jobID, step.ID)
		if err != nil {
			slog.ErrorContext(
				ctx,
				"read Terrakube step",
				"job",
				job.jobID,
				"step",
				kind,
				"err",
				err,
			)

			return fmt.Errorf("read %s for %s job %s: %w", kind, job.workspaceName, job.jobID, err)
		}

		cleaned = stripANSI(raw)
		if cleaned != "" {
			stream.finished[key] = cleaned
		}
	}

	if kind == runKindPlan {
		row.counts = extractPlanCounts(row.status, cleaned)
		row.output = trimPlanOutput(cleaned)

		return stream.appendPolicyOutput(ctx, client, steps, job, row)
	}

	row.counts = extractApplyCounts(row.status, cleaned)
	row.output = trimApplyOutput(cleaned)
	row.stateFailure = stateFailureNotice(row.status, cleaned)

	return nil
}

func (stream *jobStreamer) appendPolicyOutput(
	ctx context.Context,
	client apiClient,
	steps []jobStep,
	job trackedJob,
	row *trackedJob,
) error {
	if job.status != reconcile.StatusWaitingApproval && !isFailureStatus(job.status) {
		return nil
	}

	policyOutput, err := stream.readPolicyOutput(ctx, client, steps, job)
	if err != nil || policyOutput == "" {
		return err
	}

	if row.output == "" {
		row.output = policyOutput

		return nil
	}

	row.output += "\n\n--- Policy evaluation ---\n" + policyOutput

	return nil
}

func (stream *jobStreamer) readPolicyOutput(
	ctx context.Context,
	client apiClient,
	steps []jobStep,
	job trackedJob,
) (string, error) {
	var parts []string

	for _, step := range steps {
		if !strings.Contains(strings.ToLower(step.Name), policyStepKeyword) {
			continue
		}

		if strings.EqualFold(step.Status, stepStatusNotExecuted) ||
			strings.EqualFold(step.Status, stepStatusPending) {
			continue
		}

		key := job.jobID + stepKeySeparator + step.ID
		cleaned, ok := stream.finished[key]
		if !ok {
			raw, err := client.readStepOutput(ctx, job.jobID, step.ID)
			if err != nil {
				slog.ErrorContext(
					ctx,
					"read Terrakube policy step",
					"job",
					job.jobID,
					"step",
					step.Name,
					"err",
					err,
				)

				return "", fmt.Errorf(
					"read policy step %s for %s job %s: %w",
					step.Name,
					job.workspaceName,
					job.jobID,
					err,
				)
			}

			cleaned = strings.TrimSpace(stripANSI(raw))
			if cleaned != "" {
				stream.finished[key] = cleaned
			}
		}

		if cleaned != "" {
			parts = append(parts, cleaned)
		}
	}

	return strings.Join(parts, "\n\n"), nil
}
