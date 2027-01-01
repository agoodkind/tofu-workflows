package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/google/go-github/v93/github"
)

const (
	planChecksEnv          = "TERRAKUBE_PLAN_CHECKS"
	planCheckPrefix        = "Plan / "
	checkConclusionSuccess = "success"
	checkConclusionFailure = "failure"
	checkConclusionCancel  = "cancelled"
	maxCheckOutputBytes    = 64000
	checkFenceOverhead     = 32
)

var (
	errInvalidPlanChecks = errors.New(planChecksEnv + " must be a boolean")
	errPlanCheckRecord   = errors.New("GitHub did not return a plan check run ID")
)

type planCheckRecord struct {
	id         int64
	htmlURL    string
	status     string
	conclusion string
	detailsURL string
	title      string
	summary    string
	text       string
}

type planCheckPublisher struct {
	github   githubClient
	prNumber int
	headSHA  string
	cfg      planConfig
	enabled  bool
	records  map[string]planCheckRecord
}

type planGateState struct {
	destroyBlocked      bool
	coupledPairs        []coupledDestroyPair
	maintenanceRequired bool
}

func (service Service) shouldPublishPlanChecks() (bool, error) {
	raw := strings.TrimSpace(service.deps.Environment(planChecksEnv))
	if raw == "" {
		return false, nil
	}

	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		slog.Error("parse plan-checks setting", "value", raw, "err", err)

		return false, fmt.Errorf("%w: %q", errInvalidPlanChecks, raw)
	}

	return enabled, nil
}

func newPlanCheckPublisher(
	client githubClient,
	prNumber int,
	headSHA string,
	cfg planConfig,
	enabled bool,
) *planCheckPublisher {
	return &planCheckPublisher{
		github:   client,
		prNumber: prNumber,
		headSHA:  headSHA,
		cfg:      cfg,
		enabled:  enabled,
		records:  map[string]planCheckRecord{},
	}
}

func (publisher *planCheckPublisher) syncProgress(ctx context.Context, jobs []trackedJob) error {
	if publisher == nil || !publisher.enabled {
		return nil
	}

	for index := range jobs {
		if err := publisher.publishJob(ctx, &jobs[index], planGateState{}, false); err != nil {
			return err
		}
	}

	return nil
}

func (publisher *planCheckPublisher) finish(
	ctx context.Context,
	jobs []trackedJob,
	gates planGateState,
) error {
	if publisher == nil || !publisher.enabled {
		return nil
	}

	for index := range jobs {
		if err := publisher.publishJob(ctx, &jobs[index], gates, true); err != nil {
			return err
		}
	}

	return nil
}

func (publisher *planCheckPublisher) publishJob(
	ctx context.Context,
	job *trackedJob,
	gates planGateState,
	final bool,
) error {
	checkName := planCheckPrefix + job.workspaceName
	externalID := fmt.Sprintf(
		"%s/%s:plan:%d:%s",
		publisher.github.owner,
		publisher.github.repo,
		publisher.prNumber,
		job.workspaceID,
	)

	record, found := publisher.records[job.workspaceID]
	if !found {
		existing, err := publisher.findCheck(ctx, checkName, externalID)
		if err != nil {
			return err
		}

		record = existing
	}

	status, conclusion := planCheckStatus(job, gates, final)
	title, summary, text := publisher.formatOutput(job, gates, final)
	detailsURL := formatRunURL(
		publisher.cfg.dashboardURL,
		publisher.cfg.organization,
		job.workspaceID,
		job.jobID,
	)

	if record.id != 0 &&
		record.status == status &&
		record.conclusion == conclusion &&
		record.detailsURL == detailsURL &&
		record.title == title &&
		record.summary == summary &&
		record.text == text {
		job.checkID = record.id
		job.checkURL = record.htmlURL

		return nil
	}

	next := planCheckRecord{
		id:         record.id,
		htmlURL:    record.htmlURL,
		status:     status,
		conclusion: conclusion,
		detailsURL: detailsURL,
		title:      title,
		summary:    summary,
		text:       text,
	}

	saved, err := publisher.upsertCheckRun(ctx, job.workspaceName, checkName, externalID, next)
	if err != nil {
		return err
	}

	publisher.records[job.workspaceID] = saved
	job.checkID = saved.id
	job.checkURL = saved.htmlURL

	return nil
}

func (publisher *planCheckPublisher) upsertCheckRun(
	ctx context.Context,
	workspaceName string,
	checkName string,
	externalID string,
	record planCheckRecord,
) (planCheckRecord, error) {
	output := &github.CheckRunOutput{
		Title:   new(record.title),
		Summary: new(record.summary),
	}
	if record.text != "" {
		output.Text = new(record.text)
	}

	var conclusionPtr *string
	if record.conclusion != "" {
		conclusionPtr = new(record.conclusion)
	}

	var detailsURLPtr *string
	if record.detailsURL != "" {
		detailsURLPtr = new(record.detailsURL)
	}

	var result *github.CheckRun
	var err error

	if record.id == 0 {
		result, _, err = publisher.github.api.Checks.CreateCheckRun(
			ctx,
			publisher.github.owner,
			publisher.github.repo,
			github.CreateCheckRunOptions{
				Name:       checkName,
				HeadSHA:    publisher.headSHA,
				ExternalID: new(externalID),
				Status:     new(record.status),
				Conclusion: conclusionPtr,
				DetailsURL: detailsURLPtr,
				Output:     output,
			},
		)
	} else {
		result, _, err = publisher.github.api.Checks.UpdateCheckRun(
			ctx,
			publisher.github.owner,
			publisher.github.repo,
			record.id,
			github.UpdateCheckRunOptions{
				Name:       checkName,
				Status:     new(record.status),
				Conclusion: conclusionPtr,
				DetailsURL: detailsURLPtr,
				Output:     output,
			},
		)
	}

	if err != nil {
		slog.ErrorContext(
			ctx,
			"publish Terrakube plan check run",
			"workspace",
			workspaceName,
			"err",
			err,
		)

		return planCheckRecord{}, fmt.Errorf(
			"publish plan check run for %s: %w",
			workspaceName,
			err,
		)
	}

	if result.GetID() == 0 {
		return planCheckRecord{}, errPlanCheckRecord
	}

	record.id = result.GetID()
	if htmlURL := result.GetHTMLURL(); htmlURL != "" {
		record.htmlURL = htmlURL
	}

	return record, nil
}

func (publisher *planCheckPublisher) findCheck(
	ctx context.Context,
	checkName string,
	externalID string,
) (planCheckRecord, error) {
	options := &github.ListCheckRunsOptions{
		CheckName: new(checkName),
		Filter:    new("all"),
	}
	options.PerPage = githubStatusesPerPage

	for {
		runs, response, err := publisher.github.api.Checks.ListCheckRunsForRef(
			ctx,
			publisher.github.owner,
			publisher.github.repo,
			publisher.headSHA,
			options,
		)
		if err != nil {
			slog.ErrorContext(ctx, "list Terrakube plan check runs", "check", checkName, "err", err)

			return planCheckRecord{}, fmt.Errorf("list plan check runs for %s: %w", checkName, err)
		}

		for _, run := range runs.CheckRuns {
			if run.GetExternalID() == externalID {
				return planCheckRecord{
					id:      run.GetID(),
					htmlURL: run.GetHTMLURL(),
				}, nil
			}
		}

		if response.NextPage == 0 {
			return planCheckRecord{}, nil
		}

		options.Page = response.NextPage
	}
}

func planCheckStatus(job *trackedJob, gates planGateState, final bool) (string, string) {
	if !final && isActiveStatus(job.status) {
		if job.status == reconcile.StatusPending || job.status == reconcile.StatusQueue {
			return string(deployQueued), ""
		}

		return string(deployRunning), ""
	}

	if job.status == reconcile.StatusCancelled {
		return workflowCompletedStatus, checkConclusionCancel
	}

	if isFailureStatus(job.status) || (final && job.status == reconcile.StatusWaitingApproval) {
		return workflowCompletedStatus, checkConclusionFailure
	}

	if final && workspaceGateFailure(job, gates) != "" {
		return workflowCompletedStatus, checkConclusionFailure
	}

	if isTerminalStatus(job.status) || final {
		return workflowCompletedStatus, checkConclusionSuccess
	}

	return string(deployRunning), ""
}

func workspaceGateFailure(job *trackedJob, gates planGateState) string {
	if coupled := coupledWorkspacePeer(job.workspaceName, gates.coupledPairs); coupled != "" {
		return fmt.Sprintf("Blocked: destroys resources in coupled workspaces (%s)", coupled)
	}

	if gates.destroyBlocked && job.counts.hasCounts && job.counts.destroy > 0 {
		return fmt.Sprintf(
			"Blocked: destroys %d resource(s) without %s label",
			job.counts.destroy,
			allowDestroyLabel,
		)
	}

	if gates.maintenanceRequired {
		return "Blocked: operator maintenance required before merge"
	}

	return ""
}

func coupledWorkspacePeer(workspace string, pairs []coupledDestroyPair) string {
	for _, pair := range pairs {
		if pair.downstream == workspace || pair.upstream == workspace {
			return pair.downstream + " -> " + pair.upstream
		}
	}

	return ""
}

func (publisher *planCheckPublisher) formatOutput(
	job *trackedJob,
	gates planGateState,
	final bool,
) (string, string, string) {
	title := planCheckTitle(job, gates, final)
	var summaryParts []string

	if runURL := formatRunURL(
		publisher.cfg.dashboardURL,
		publisher.cfg.organization,
		job.workspaceID,
		job.jobID,
	); runURL != "" {
		summaryParts = append(
			summaryParts,
			fmt.Sprintf("[View Terrakube run #%s](%s)", job.jobID, runURL),
		)
	} else if job.jobID != "" {
		summaryParts = append(summaryParts, fmt.Sprintf("Terrakube run `#%s`", job.jobID))
	}

	if final {
		if reason := workspaceGateFailure(job, gates); reason != "" {
			summaryParts = append(summaryParts, reason)
		} else if job.status == reconcile.StatusWaitingApproval {
			summaryParts = append(
				summaryParts,
				"Policy check paused this plan in Terrakube. "+
					"Review the policy output and submit an override in Terrakube if approved.",
			)
		}
	}

	summary := strings.Join(summaryParts, "\n\n")
	if summary == "" {
		summary = title
	}

	content, language := workspaceOutput(*job, runKindPlan)
	if content == "" {
		return title, summary, ""
	}

	fence := safeCodeFence(content)
	budget := maxCheckOutputBytes - len(fence)*2 - len(language) - checkFenceOverhead
	body := truncateOutput(content, budget)
	text := fence + language + "\n" + body + "\n" + fence

	return title, summary, text
}

func planCheckTitle(job *trackedJob, gates planGateState, final bool) string {
	if final {
		if reason := workspaceGateFailure(job, gates); reason != "" {
			return reason
		}
	}

	if job.status == reconcile.StatusCompleted && job.counts.hasCounts {
		if !job.counts.hasChanges() {
			return summaryNoChanges
		}

		if job.counts.imported > 0 {
			return fmt.Sprintf(
				"Plan: %d to import, %d to add, %d to change, %d to destroy",
				job.counts.imported,
				job.counts.add,
				job.counts.change,
				job.counts.destroy,
			)
		}

		return fmt.Sprintf(
			"Plan: %d to add, %d to change, %d to destroy",
			job.counts.add,
			job.counts.change,
			job.counts.destroy,
		)
	}

	_, label := statusDisplay(job.status, runKindPlan, job.counts)

	return label
}
