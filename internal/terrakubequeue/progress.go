package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
)

const (
	planCommentIDEnv  = "TERRAKUBE_PLAN_COMMENT_ID"
	planCommentNewEnv = "TERRAKUBE_PLAN_COMMENT_NEW"
	planOwnerEnv      = "TERRAKUBE_PLAN_OWNER"
	planRunURLEnv     = "TERRAKUBE_PLAN_RUN_URL"
	planOIDCTokenEnv  = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
	maxPlanErrorBytes = 6000
)

var (
	errPlanComment    = errors.New("invalid preparation comment ID or run marker")
	errPlanSuperseded = errors.New("another run owns the plan comment")
	credentialLine    = regexp.MustCompile(
		`(?i)authorization\s*[:=]|bearer\s|(?:password|secret|token|api[_-]?key|cookie)["']?\s*[:=]|` +
			`://\S+@|https?://\S+\?|gh[pousr]_|github_pat_|eyJ[\w-]+\.[\w-]+\.|-----BEGIN .*PRIVATE KEY`,
	)
)

type planComment struct {
	github   githubClient
	prNumber int
	id       int64
	owner    string
	body     string
	previous bool
	series   commentSeries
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

	comment.body = current.GetBody()

	return nil
}

func (service Service) reportPlanError(
	ctx context.Context,
	request PlanRequest,
	cause error,
) error {
	repository, err := service.resolveRepository()
	if err != nil {
		return err
	}

	env := service.deps.Environment
	client, err := newGitHubClient(env, repository, service.deps.HTTPClient)
	if err != nil {
		return err
	}

	comment, err := service.findPlanComment(ctx, client, request.PRNumber)
	if err != nil {
		return err
	}

	message := fmt.Sprintf("Error: plan PR #%d at %s: %v", request.PRNumber, request.Head, cause)
	body, err := renderTemplate(
		"interruptedPlan",
		planFailure{
			Marker:  planCommentMarker,
			Heading: headingData{planCommentHeading, shortCommitSHA(request.Head)},
			Message: planErrorLog(message, env),
			Run:     env(planRunURLEnv),
		},
	)
	if err != nil {
		return err
	}

	// Keep workspace results below the heading when polling stops early.
	_, progress, _ := strings.Cut(comment.body, "\n\n")
	if !strings.HasPrefix(progress, "⏳") {
		body += "\n" + progress
	}

	_, err = client.upsertStickyComment(ctx, request.PRNumber, comment.id, body)

	return err
}

type planFailure struct {
	Marker       string
	Heading      headingData
	Message, Run string
}

func planErrorLog(message string, env func(string) string) string {
	for _, key := range []string{githubAuthEnv, ghAuthEnv, planOIDCTokenEnv} {
		if value := env(key); value != "" {
			message = strings.ReplaceAll(message, value, "[redacted]")
		}
	}

	var log strings.Builder

	for line := range strings.SplitSeq(message, "\n") {
		if credentialLine.MatchString(line) {
			log.WriteString("    [redacted]\n")

			break
		}

		log.WriteString("    " + line + "\n")
	}

	output := log.String()
	if len(output) > maxPlanErrorBytes {
		return "    [Earlier output omitted.]\n    " +
			strings.ToValidUTF8(output[len(output)-maxPlanErrorBytes:], "")
	}

	return output
}

func (comment *planComment) publish(ctx context.Context, pages []string) error {
	commentID, err := comment.series.publish(
		ctx,
		comment.github,
		comment.prNumber,
		comment.id,
		planCommentMarker,
		pages,
		comment.checkOwner,
	)
	if err != nil {
		slog.ErrorContext(ctx, "publish plan comment", "pr", comment.prNumber, "err", err)

		return fmt.Errorf("publish plan comment on PR #%d: %w", comment.prNumber, err)
	}

	comment.id = commentID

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

	header, err := renderTemplate(
		"heading",
		headingData{planCommentHeading, shortCommitSHA(headSHA)},
	)
	if err != nil {
		return err
	}

	first := marker + "\n" + header + stackNotice(cfg.baseBranch)
	pages, err := renderCommentsWithDetails(
		first,
		header,
		runKindPlan,
		cfg.dashboardURL,
		cfg.organization,
		jobs,
		!cfg.compactComments,
	)
	if err != nil {
		return err
	}

	comment.series.deferCleanup = true
	defer func() { comment.series.deferCleanup = false }()

	return comment.publish(ctx, pages)
}
