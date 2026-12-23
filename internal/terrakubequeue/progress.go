package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const (
	planCommentIDEnv  = "TERRAKUBE_PLAN_COMMENT_ID"
	planCommentNewEnv = "TERRAKUBE_PLAN_COMMENT_NEW"
	planOwnerEnv      = "TERRAKUBE_PLAN_OWNER"
)

var (
	errPlanComment    = errors.New("invalid preparation comment ID or run marker")
	errPlanSuperseded = errors.New("another run owns the plan comment")
)

type planComment struct {
	github   githubClient
	prNumber int
	id       int64
	owner    string
	previous bool
	lastBody string
}

func (service Service) findPlanComment(
	ctx context.Context,
	github githubClient,
	prNumber int,
) (*planComment, error) {
	env := service.deps.Environment
	comment := &planComment{github: github, prNumber: prNumber, owner: env(planOwnerEnv)}
	rawID := env(planCommentIDEnv)
	if rawID == "" && comment.owner == "" {
		commentID, found, err := github.findStickyComment(ctx, prNumber, planCommentMarker)
		if err != nil {
			slog.ErrorContext(ctx, "find plan comment", "pr", prNumber, "err", err)

			return nil, fmt.Errorf("find plan comment on PR #%d: %w", prNumber, err)
		}

		comment.id = commentID
		comment.previous = found

		return comment, nil
	}

	commentID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || commentID <= 0 || comment.owner == "" {
		return nil, errPlanComment
	}

	comment.id = commentID
	comment.previous = env(planCommentNewEnv) != "true"
	if err := comment.checkOwner(ctx); err != nil {
		return nil, err
	}

	return comment, nil
}

// Check ownership before submitting jobs and before each edit. A newer run
// replaces the marker even when it retries the same commit.
func (comment *planComment) checkOwner(ctx context.Context) error {
	if comment.owner == "" {
		return nil
	}

	client := comment.github
	current, _, err := client.api.Issues.GetComment(ctx, client.owner, client.repo, comment.id)
	if err != nil {
		slog.ErrorContext(ctx, "read plan comment", "comment", comment.id, "err", err)

		return fmt.Errorf("read plan comment %d: %w", comment.id, err)
	}

	if !strings.HasPrefix(current.GetBody(), planCommentMarker+"\n"+comment.owner+"\n") {
		return errPlanSuperseded
	}

	return nil
}

func (comment *planComment) publish(ctx context.Context, body string) error {
	if body == comment.lastBody {
		return nil
	}

	if err := comment.checkOwner(ctx); err != nil {
		return err
	}

	commentID, err := comment.github.upsertStickyComment(ctx, comment.prNumber, comment.id, body)
	if err != nil {
		slog.ErrorContext(ctx, "publish plan comment", "pr", comment.prNumber, "err", err)

		return fmt.Errorf("publish plan comment on PR #%d: %w", comment.prNumber, err)
	}

	comment.id = commentID
	comment.lastBody = body

	return nil
}

func (comment *planComment) progress(
	ctx context.Context,
	cfg planConfig,
	headSHA string,
	jobs []trackedJob,
) error {
	marker := planCommentMarker
	if comment.owner != "" {
		marker += "\n" + comment.owner
	}

	body := renderJobComment(
		marker,
		planCommentHeading,
		runKindPlan,
		headSHA,
		cfg.dashboardURL,
		cfg.organization,
		jobs,
		false,
	)

	return comment.publish(ctx, body)
}

func planStatus(jobs []trackedJob) string {
	var status string

	for _, job := range jobs {
		if job.status == reconcile.StatusRunning {
			return "🔄 Planning in progress"
		}

		if job.status == reconcile.StatusWaitingApproval {
			status = "⏸️ Waiting for approval"
		}

		if status == "" && isActiveStatus(job.status) {
			status = "⏳ Plan queued"
		}
	}

	return status
}
