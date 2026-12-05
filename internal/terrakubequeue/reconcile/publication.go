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

type publicationRequest struct {
	id   string
	jobs Publications
}

// Run deploys reviewed infrastructure and image publications in one workspace.
// It checks earlier jobs before submitting another one.
// For example, publication "12345-2" can start another plan for the same
// reviewed Configs revision.
func Run(
	ctx context.Context,
	baseline string,
	source Source,
	jobs Jobs,
	publications Publications,
	publication string,
	wait func(context.Context) error,
) error {
	if publication != "" {
		exists, err := publications.HasPublication(ctx, publication)
		if err != nil {
			slog.ErrorContext(ctx, "look up submitted image publication", "error", err)

			return fmt.Errorf("look up publication %s: %w", publication, err)
		}

		if exists {
			publication = ""
		}
	}

	return run(
		ctx,
		baseline,
		source,
		jobs,
		wait,
		publicationRequest{id: publication, jobs: publications},
	)
}

func (request publicationRequest) busy(
	ctx context.Context,
	jobs Jobs,
	current string,
) (bool, error) {
	latest, err := request.jobs.LatestPublication(ctx)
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

		return true, nil
	case StatusCancelled, StatusRejected:
		if latest.Revision == current {
			return false, ErrReconcileApply
		}
	case StatusCompleted, StatusNoChanges, StatusFailed:
		if latest.Revision == current {
			return false, verifyTerminal(ctx, jobs, job, current)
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

func (request publicationRequest) submit(ctx context.Context, revision string) error {
	if request.id == "" {
		return nil
	}

	exists, err := request.jobs.HasPublication(ctx, request.id)
	if err != nil {
		slog.ErrorContext(ctx, "check existing image publication", "error", err)

		return fmt.Errorf("check publication %s: %w", request.id, err)
	}

	if exists {
		return nil
	}

	job, err := request.jobs.SubmitPublication(ctx, revision, request.id)
	if err != nil {
		slog.ErrorContext(ctx, "submit image publication", "error", err)

		return fmt.Errorf("queue publication %s for %s: %w", request.id, revision, err)
	}

	if job == "" {
		slog.ErrorContext(
			ctx,
			"image publication response omitted job ID",
			"publication",
			request.id,
			"err",
			ErrQueue,
		)

		return fmt.Errorf(
			"%w: Terrakube did not return a job ID for publication %s",
			ErrQueue,
			request.id,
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
		request.id,
	)

	return nil
}
