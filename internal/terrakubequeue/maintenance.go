package terrakubequeue

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/google/go-github/v93/github"
)

const (
	reviewedPlanEnv        = "TERRAKUBE_REVIEWED_PLAN_TEMPLATE_ID"
	reviewedApplyEnv       = "TERRAKUBE_REVIEWED_APPLY_TEMPLATE_ID"
	reviewedLabel          = "maintenance-false-positive"
	manualMaintenanceLabel = "requires-maintenance"
	githubActorEnv         = "GITHUB_ACTOR"
	labeledEventAction     = "labeled"
	firstRunAttemptText    = "1"
)

type maintenanceApproval struct {
	number int
	head   string
}

// Check each merge separately when a dispatch includes multiple commits.
func (client githubClient) maintenanceApproval(
	ctx context.Context,
	sha string,
) (*maintenanceApproval, error) {
	pulls, response, err := client.api.PullRequests.ListPullRequestsWithCommit(
		ctx,
		client.owner,
		client.repo,
		sha,
		&github.ListOptions{PerPage: githubCommentsPerPage},
	)
	if err != nil {
		slog.ErrorContext(ctx, "Find merged PR", "err", err)

		return nil, fmt.Errorf("check maintenance approval for %s: %w", sha, err)
	}

	if response.NextPage != 0 {
		return nil, nil
	}

	var match *github.PullRequest

	for _, pull := range pulls {
		if !isMergedPR(pull) || pull.GetMergeCommitSHA() != sha ||
			pull.GetBase().GetRef() != mainBranchName {
			continue
		}

		if match != nil {
			return nil, nil
		}

		match = pull
	}

	if match == nil || !hasReviewLabel(match) {
		return nil, nil
	}

	return client.checkReviewer(ctx, match)
}

func hasReviewLabel(pull *github.PullRequest) bool {
	approved := false

	for _, label := range pull.Labels {
		switch strings.ToLower(label.GetName()) {
		case "requires-maintenance":
			return false
		case reviewedLabel:
			approved = true
		}
	}

	return approved
}

func (client githubClient) checkReviewer(
	ctx context.Context,
	pull *github.PullRequest,
) (*maintenanceApproval, error) {
	opts := &github.ListOptions{PerPage: githubCommentsPerPage}

	var last *github.IssueEvent

	for {
		events, response, err := client.api.Issues.ListIssueEvents(
			ctx,
			client.owner,
			client.repo,
			pull.GetNumber(),
			opts,
		)
		if err != nil {
			slog.ErrorContext(ctx, "Read label history", "err", err)

			return nil, fmt.Errorf("check maintenance label history: %w", err)
		}

		for _, event := range events {
			if strings.EqualFold(event.GetLabel().GetName(), reviewedLabel) {
				last = event
			}
		}

		if response.NextPage == 0 {
			break
		}

		opts.Page = response.NextPage
	}

	if last.GetEvent() != "labeled" || !strings.EqualFold(
		last.GetActor().GetLogin(),
		client.owner,
	) ||
		last.CreatedAt == nil ||
		!last.CreatedAt.Before(pull.MergedAt.Time) {
		return nil, nil
	}

	head := canonicalCommit(pull.GetHead().GetSHA())
	if head == "" {
		return nil, nil
	}

	return &maintenanceApproval{number: pull.GetNumber(), head: head}, nil
}

// Match the workspace and the final PR revision.
func (client apiClient) reviewedWorkspace(
	ctx context.Context,
	approval *maintenanceApproval,
	reviewedPlan string,
) (bool, error) {
	client.Template = reviewedPlan
	jobs, err := client.lookupByComment(ctx, fmt.Sprintf(prCommentFormat, approval.number))
	if err != nil {
		return false, err
	}

	job, found := selectReusablePlanJob(jobs, approval.head)

	return found &&
		(job.Status == reconcile.StatusCompleted || job.Status == reconcile.StatusNoChanges), nil
}

func (service Service) applyReviewedPlanTemplate(
	ctx context.Context,
	github githubClient,
	request PlanRequest,
	cfg *planConfig,
) error {
	template := strings.TrimSpace(service.deps.Environment(reviewedPlanEnv))
	hasPerTemplateReview := anyReviewedPlanTemplate(cfg.templates)
	if template == "" && !hasPerTemplateReview {
		return nil
	}

	approved, err := service.reviewedPlanApproved(ctx, github, request)
	if err != nil || !approved {
		return err
	}

	if template != "" {
		if !isCanonicalUUID(template) {
			return errMissingAPISettings
		}

		cfg.planTemplate = template
	}

	cfg.reviewed = true

	return nil
}

func (service Service) reviewedPlanApproved(
	ctx context.Context,
	github githubClient,
	request PlanRequest,
) (bool, error) {
	if !strings.EqualFold(request.Action, labeledEventAction) ||
		!strings.EqualFold(request.Label, reviewedLabel) {
		return false, nil
	}

	actor := strings.TrimSpace(service.deps.Environment(githubActorEnv))
	if !strings.EqualFold(actor, github.owner) {
		return false, nil
	}

	attempt := strings.TrimSpace(service.deps.Environment(githubRunAttemptEnv))
	if attempt != "" && attempt != firstRunAttemptText {
		return false, nil
	}

	approved, err := github.hasLabel(ctx, request.PRNumber, reviewedLabel)
	if err != nil || !approved {
		return false, err
	}

	blocked, err := github.hasLabel(ctx, request.PRNumber, manualMaintenanceLabel)
	if err != nil || blocked {
		return false, err
	}

	if extraLabel := strings.TrimSpace(
		service.deps.Environment("TERRAKUBE_MAINTENANCE_LABEL"),
	); extraLabel != "" && !strings.EqualFold(extraLabel, manualMaintenanceLabel) {
		blocked, err = github.hasLabel(ctx, request.PRNumber, extraLabel)
		if err != nil || blocked {
			return false, err
		}
	}

	return true, nil
}

func (client apiClient) submitWithReview(
	ctx context.Context,
	cfg submitConfig,
	sha string,
) (string, error) {
	reviewedPlan, reviewedApply := resolveReviewedTemplatesForWorkspace(cfg, client.Workspace)
	if cfg.approval != nil && reviewedPlan != "" && reviewedApply != "" {
		approved, err := client.reviewedWorkspace(ctx, cfg.approval, reviewedPlan)
		if err != nil {
			return "", err
		}

		if approved {
			client.Template = reviewedApply
			slog.InfoContext(
				ctx,
				"Apply reviewed maintenance false positive",
				"pr",
				cfg.approval.number,
				"workspace",
				client.Workspace,
				"commit",
				sha,
			)
		}
	}

	return client.SubmitCommit(ctx, sha)
}

func resolveAllowedTemplates(
	fallback *TerrakubeConfig,
	defaultApply string,
	defaultPlan string,
	envReviewedPlan string,
	envReviewedApply string,
) map[string]TemplatePair {
	allowed := map[string]TemplatePair{}
	if fallback != nil && len(fallback.Templates) > 0 {
		for _, pair := range fallback.Templates {
			allowed[pair.Apply] = pair
		}

		return allowed
	}

	if defaultApply != "" {
		allowed[defaultApply] = TemplatePair{
			Apply:         defaultApply,
			Plan:          defaultPlan,
			ReviewedPlan:  envReviewedPlan,
			ReviewedApply: envReviewedApply,
		}
	}

	return allowed
}

func anyReviewedPlanTemplate(templates map[string]TemplatePair) bool {
	for _, pair := range templates {
		if pair.ReviewedPlan != "" {
			return true
		}
	}

	return false
}

func anyReviewedApplyTemplate(templates map[string]TemplatePair, fallback string) bool {
	if fallback != "" {
		return true
	}

	for _, pair := range templates {
		if pair.ReviewedApply != "" {
			return true
		}
	}

	return false
}

func firstPlanTemplate(templates map[string]TemplatePair) string {
	var plans []string

	for _, pair := range templates {
		if pair.Plan != "" {
			plans = append(plans, pair.Plan)
		}
	}

	if len(plans) == 0 {
		return ""
	}

	slices.Sort(plans)

	return plans[0]
}

func firstApplyTemplate(templates map[string]TemplatePair) string {
	var applies []string

	for _, pair := range templates {
		if pair.Apply != "" {
			applies = append(applies, pair.Apply)
		}
	}

	if len(applies) == 0 {
		return ""
	}

	slices.Sort(applies)

	return applies[0]
}

func allApplyTemplates(
	templates map[string]TemplatePair,
	fallbackApply string,
	fallbackReviewed string,
) []string {
	seen := map[string]bool{}
	var result []string

	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}

	for _, pair := range templates {
		add(pair.Apply)
		add(pair.ReviewedApply)
	}

	add(fallbackApply)
	add(fallbackReviewed)
	slices.Sort(result)

	return result
}

func resolveReviewedTemplatesForWorkspace(cfg submitConfig, workspaceID string) (string, string) {
	if pair, ok := cfg.workspaceTemplates[workspaceID]; ok {
		if pair.ReviewedPlan != "" && pair.ReviewedApply != "" {
			return pair.ReviewedPlan, pair.ReviewedApply
		}

		if len(cfg.templates) > 1 {
			return "", ""
		}
	}

	return cfg.reviewedPlan, cfg.reviewedTemplate
}
