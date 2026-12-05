// Package reconcile advances one deployment workspace in merge order.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// Job states control when the queue can advance.
const (
	StatusPending         Status = "pending"
	StatusQueue           Status = "queue"
	StatusRunning         Status = "running"
	StatusWaitingApproval Status = "waitingApproval"
	StatusApproved        Status = "approved"
	StatusCompleted       Status = "completed"
	StatusNoChanges       Status = "noChanges"
	StatusFailed          Status = "failed"
	StatusCancelled       Status = "cancelled"
	StatusRejected        Status = "rejected"
	waitingMessage               = "Reviewed commit is waiting for its workspace"
	terminalMessage              = "Terrakube job finished"
	logCommit                    = "commit"
	logJob                       = "job"
	logStatus                    = "status"
)

// Source reads reviewed commits and claims each promotion before job
// submission. A claim succeeds only if the promotion branch still points to
// the expected commit.
type Source interface {
	Promotion(ctx context.Context) (string, error)
	NextCommit(ctx context.Context, current string) (string, error)
	Promote(ctx context.Context, current, next string) error
}

// ErrReconcileApply requires an operator to check the workspace before the
// queue advances.
var ErrReconcileApply = errors.New(
	"deployment queue paused after a failed, cancelled or rejected job",
)

// ErrQueue indicates that the queue could not reconcile a deployment.
var ErrQueue = errors.New("queue reconciliation failed")

// Status is the state reported for a deployment job.
type Status string

// FailurePolicy determines whether a workspace can advance after a failed job.
type FailurePolicy string

const (
	// PauseOnFailure waits for operator intervention after a failed job.
	PauseOnFailure FailurePolicy = "pause"
	// ContinueOnFailure processes subsequent commits after a failed job.
	ContinueOnFailure FailurePolicy = "continue"
)

// Valid reports whether a failure policy is supported.
//
// Run rejects unsupported values before checking Terrakube jobs.
//
//   - Use PauseOnFailure when an operator must review failed jobs.
//   - Use ContinueOnFailure to process later commits after a job fails.
func (policy FailurePolicy) Valid() bool {
	return policy == PauseOnFailure || policy == ContinueOnFailure
}

// Job records a deployment job's status and the commit reported by its
// executor. Before advancing, the queue checks that commit against the
// workspace's promotion branch.
type Job struct {
	ID     string
	Status Status
	Commit string
}

// Jobs reads and submits deployment jobs.
type Jobs interface {
	Lookup(ctx context.Context, sha string) ([]Job, error)
	Submit(ctx context.Context, sha string) (string, error)
}

func step(
	ctx context.Context,
	baseline string,
	source Source,
	jobs Jobs,
	publication *PublicationQueue,
	policy FailurePolicy,
) (bool, error) {
	current, err := source.Promotion(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "read promotion branch", "err", err)

		return false, fmt.Errorf("read promotion branch: %w", err)
	}

	if current != baseline {
		matches, err := jobs.Lookup(ctx, current)
		if err != nil {
			slog.ErrorContext(ctx, "look up promotion job", "commit", current, "err", err)

			return false, fmt.Errorf("look up job for promotion %s: %w", current, err)
		}

		if len(matches) != 1 {
			return false, fmt.Errorf(
				"%w: promotion %s has %d matching jobs; reconcile the existing submission",
				ErrQueue,
				current,
				len(matches),
			)
		}

		job := matches[0]
		switch job.Status {
		case StatusPending, StatusQueue, StatusRunning, StatusWaitingApproval, StatusApproved:
			next, err := findNextCommit(ctx, source, current)
			logWaitingCommit(ctx, next, job)

			return next != "" || hasPublication(publication), err
		case StatusCancelled, StatusRejected:
			logTerminalJob(ctx, job, current)

			return false, ErrReconcileApply
		case StatusCompleted, StatusNoChanges, StatusFailed:
			if err := verifyTerminal(ctx, job, current, policy); err != nil {
				return false, err
			}
		default:
			return false, fmt.Errorf(
				"%w: job %s for %s has status %q; inspect the job",
				ErrQueue,
				job.ID,
				current,
				job.Status,
			)
		}
	}

	next, err := findNextCommit(ctx, source, current)
	if err != nil {
		return false, err
	}

	if publication != nil {
		busy, err := publication.busy(ctx, current, next, policy)
		if err != nil || busy {
			return busy && (next != "" || hasPublication(publication)), err
		}
	}

	if next == "" {
		return false, publication.submit(ctx, current)
	}

	if err := source.Promote(ctx, current, next); err != nil {
		slog.ErrorContext(ctx, "advance promotion branch", "commit", next, "err", err)

		return false, fmt.Errorf("advance promotion branch to %s: %w", next, err)
	}

	jobID, err := jobs.Submit(ctx, next)
	if err != nil {
		slog.ErrorContext(ctx, "job submission failed", "commit", next, "error", err)

		return false, fmt.Errorf("promotion %s requires job lookup before retry: %w", next, err)
	}

	if jobID == "" {
		return false, fmt.Errorf("%w: Terrakube did not return a job ID for %s", ErrQueue, next)
	}

	slog.InfoContext(ctx, "submitted Terrakube job", "job", jobID, "commit", next)
	following, err := findNextCommit(ctx, source, next)

	return following != "" || hasPublication(publication), err
}

func findNextCommit(ctx context.Context, source Source, current string) (string, error) {
	next, err := source.NextCommit(ctx, current)
	if err != nil {
		slog.ErrorContext(ctx, "read next reviewed commit", "commit", current, "err", err)

		return "", fmt.Errorf("read next reviewed commit after %s: %w", current, err)
	}

	return next, nil
}

func logWaitingCommit(ctx context.Context, next string, job Job) {
	if next != "" {
		slog.InfoContext(
			ctx,
			waitingMessage,
			logCommit,
			next,
			logJob,
			job.ID,
			logStatus,
			job.Status,
		)
	}
}

func verifyTerminal(ctx context.Context, job Job, current string, policy FailurePolicy) error {
	// A failed checkout can finish before Terrakube records its commit.
	// The lookup already matched the job's workspace, template and claim.
	if job.Commit != current && (job.Status != StatusFailed || job.Commit != "") {
		slog.ErrorContext(
			ctx,
			"unexpected executor commit",
			"job",
			job.ID,
			"expected",
			current,
			"actual",
			job.Commit,
			"err",
			ErrQueue,
		)

		return fmt.Errorf(
			"%w: job %s finished at %q, expected %s",
			ErrQueue,
			job.ID,
			job.Commit,
			current,
		)
	}

	logTerminalJob(ctx, job, current)
	if job.Status != StatusFailed {
		return nil
	}

	if policy != ContinueOnFailure {
		return fmt.Errorf("%w: job %s failed for %s", ErrReconcileApply, job.ID, current)
	}

	slog.WarnContext(ctx, "Continue after failed Terrakube job", "job", job.ID, "commit", current)

	return nil
}

func logTerminalJob(ctx context.Context, job Job, commit string) {
	slog.InfoContext(ctx, terminalMessage, logJob, job.ID, logCommit, commit, logStatus, job.Status)
}

func run(
	ctx context.Context,
	baseline string,
	source Source,
	jobs Jobs,
	wait func(context.Context) error,
	publication *PublicationQueue,
	policy FailurePolicy,
) error {
	for {
		pending, err := step(ctx, baseline, source, jobs, publication, policy)
		if err != nil || !pending {
			return err
		}

		if err := wait(ctx); err != nil {
			return err
		}
	}
}
