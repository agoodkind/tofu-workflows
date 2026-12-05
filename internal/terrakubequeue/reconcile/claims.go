package reconcile

import (
	"context"
	"fmt"
	"log/slog"
)

// PublicationClaims marks a workspace before a request can start an apply.
type PublicationClaims interface {
	PendingPublication(ctx context.Context) (string, error)
	ClaimPublication(ctx context.Context, revision, publication string) error
	ReleasePublication(ctx context.Context, publication string) error
}

func hasPublication(queue *PublicationQueue) bool {
	return queue != nil && queue.ID != ""
}

func (queue *PublicationQueue) confirmPending(ctx context.Context) error {
	pending, err := queue.Claims.PendingPublication(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "read pending image publication", "err", err)

		return fmt.Errorf("read pending image publication: %w", err)
	}

	if pending == "" {
		return nil
	}

	confirmed, err := queue.Jobs.HasPublication(ctx, pending)
	if err != nil {
		slog.ErrorContext(ctx, "verify pending image publication", "err", err)

		return fmt.Errorf("verify publication %s: %w", pending, err)
	}

	if !confirmed {
		slog.ErrorContext(
			ctx,
			"pending image job is not visible",
			"publication",
			pending,
			"err",
			ErrQueue,
		)

		return fmt.Errorf(
			"%w: verify Terrakube job for pending publication %s before clearing its Git tag",
			ErrQueue,
			pending,
		)
	}

	if err := queue.Claims.ReleasePublication(ctx, pending); err != nil {
		slog.ErrorContext(ctx, "clear verified image publication claim", "err", err)

		return fmt.Errorf("clear claim for publication %s: %w", pending, err)
	}

	return nil
}

func (queue *PublicationQueue) skipSubmitted(ctx context.Context) error {
	if queue.ID == "" {
		return nil
	}

	exists, err := queue.Jobs.HasPublication(ctx, queue.ID)
	if err != nil {
		slog.ErrorContext(ctx, "look up submitted image publication", "err", err)

		return fmt.Errorf("look up publication %s: %w", queue.ID, err)
	}

	if exists {
		queue.ID = ""
	}

	return nil
}
