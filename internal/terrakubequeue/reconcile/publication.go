package reconcile

import (
	"context"
	"fmt"
	"log/slog"
)

// PublicationJob pairs a job result with its required Configs revision.
type PublicationJob struct {
	Result   Job
	Revision string
}

// Publications reads and submits jobs for image publications in one workspace.
type Publications interface {
	LatestPublication(ctx context.Context) (*PublicationJob, error)
	HasPublication(ctx context.Context, publication string) (bool, error)
	SubmitPublication(ctx context.Context, revision, publication string) (string, error)
}

// PublicationQueue tracks requests until Terrakube confirms each submission.
type PublicationQueue struct {
	Jobs   Publications
	Claims PublicationClaims
	ID     string
}

// Run deploys reviewed infrastructure and image publications in one workspace.
//
// It checks earlier jobs before submitting another one.
//
// For example, reconcile a publication for an unchanged Configs revision.
//
//	err := Run(ctx, baseline, source, jobs, publicationQueue, PauseOnFailure, wait)
func Run(
	ctx context.Context,
	baseline string,
	source Source,
	jobs Jobs,
	publicationQueue *PublicationQueue,
	policy FailurePolicy,
	wait func(context.Context) error,
) error {
	if policy == "" {
		policy = PauseOnFailure
	}

	if !policy.Valid() {
		err := fmt.Errorf("%w: invalid job failure policy %q", ErrQueue, policy)
		slog.ErrorContext(ctx, "Reject deployment failure policy", "err", err)

		return err
	}

	if publicationQueue != nil {
		if err := publicationQueue.confirmPending(ctx); err != nil {
			return err
		}

		queue := *publicationQueue
		if err := queue.skipSubmitted(ctx); err != nil {
			return err
		}

		publicationQueue = &queue
	}

	return run(ctx, baseline, source, jobs, wait, publicationQueue, policy)
}

func (queue *PublicationQueue) busy(
	ctx context.Context,
	current string,
	next string,
	policy FailurePolicy,
) (bool, error) {
	latest, err := queue.Jobs.LatestPublication(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "read latest image job", "error", err)

		return false, fmt.Errorf("read latest image job: %w", err)
	}

	if latest == nil {
		return false, nil
	}

	job := latest.Result
	switch job.Status {
	case StatusPending, StatusQueue, StatusRunning, StatusWaitingApproval, StatusApproved:
		if latest.Revision != current {
			slog.ErrorContext(
				ctx,
				"image job uses an earlier revision",
				"job",
				job.ID,
				"err",
				ErrReconcileApply,
			)

			return false, fmt.Errorf(
				"%w: job %s still uses earlier revision %s",
				ErrReconcileApply,
				job.ID,
				latest.Revision,
			)
		}

		logWaitingCommit(ctx, next, job)

		return true, nil
	case StatusCancelled, StatusRejected:
		if latest.Revision == current {
			return false, ErrReconcileApply
		}
	case StatusCompleted, StatusNoChanges, StatusFailed:
		if latest.Revision == current {
			return false, verifyTerminal(ctx, job, current, policy)
		}
	default:
		slog.ErrorContext(
			ctx,
			"image job has an unknown status",
			"job",
			job.ID,
			"status",
			job.Status,
			"err",
			ErrQueue,
		)

		return false, fmt.Errorf(
			"%w: publication job %s has status %q",
			ErrQueue,
			job.ID,
			job.Status,
		)
	}

	return false, nil
}

func (queue *PublicationQueue) submit(ctx context.Context, revision string) error {
	if queue == nil || queue.ID == "" {
		return nil
	}

	if err := queue.Claims.ClaimPublication(ctx, revision, queue.ID); err != nil {
		slog.ErrorContext(ctx, "claim image publication", "err", err)

		return fmt.Errorf("claim publication %s: %w", queue.ID, err)
	}

	job, err := queue.Jobs.SubmitPublication(ctx, revision, queue.ID)
	if err != nil {
		slog.ErrorContext(ctx, "submit image publication", "error", err)

		return fmt.Errorf("queue publication %s for %s: %w", queue.ID, revision, err)
	}

	if job == "" {
		slog.ErrorContext(
			ctx,
			"image publication response omitted job ID",
			"publication",
			queue.ID,
			"err",
			ErrQueue,
		)

		return fmt.Errorf(
			"%w: Terrakube did not return a job ID for publication %s",
			ErrQueue,
			queue.ID,
		)
	}

	slog.InfoContext(
		ctx,
		"submitted Terrakube image job",
		"job",
		job,
		"commit",
		revision,
		"publication",
		queue.ID,
	)

	return nil
}
