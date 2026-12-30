package terrakubequeue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/go-github/v93/github"
)

type deploymentState string

const (
	deployQueued   deploymentState = "queued"
	deployRunning  deploymentState = "in_progress"
	deployError    deploymentState = "error"
	deployInactive deploymentState = "inactive"
)

type releaseReport struct {
	githubClient

	key               string
	sha               string
	environment       string
	check, deployment releaseRecord
	lastState         deploymentState
	lastURL           string
}

type releaseRecord struct {
	id    int64
	state deploymentState
	url   string
}

type releasePayload struct {
	Attempt string `json:"terrakube_attempt"`
}

var errReleaseRecord = errors.New("GitHub did not return a release record ID")

func (record releaseRecord) needsUpdate(state deploymentState, url string) bool {
	switch record.state {
	case deployQueued:
		return state != record.state || url != record.url
	case deployRunning:
		return state != deployQueued && (state != record.state || url != record.url)
	case deployInactive, deployError:
		return false
	case "":
		return true
	default:
		// A replay must not overwrite a completed deployment with a new queue event.
		return false
	}
}

func (report *releaseReport) publish(ctx context.Context, state deploymentState, url string) error {
	if state == report.lastState && url == report.lastURL {
		return nil
	}

	report.lastState, report.lastURL = state, url
	checkErr := report.publishCheck(ctx, state, url)
	deployErr := report.publishDeployment(ctx, state, url)

	if checkErr != nil && deployErr != nil {
		slog.WarnContext(
			ctx,
			"GitHub rejected both release updates",
			"environment",
			report.environment,
		)
	}

	return errors.Join(checkErr, deployErr)
}

func (report *releaseReport) checkName() string {
	label := report.environment
	if label == "qa" {
		label = "QA"
	}

	return "Deploy to " + label
}

func (report *releaseReport) findCheck(ctx context.Context) error {
	options := &github.ListCheckRunsOptions{
		CheckName: new(report.checkName()),
		Filter:    new("all"),
	}
	options.PerPage = githubStatusesPerPage

	for {
		runs, response, err := report.api.Checks.ListCheckRunsForRef(
			ctx,
			report.owner,
			report.repo,
			report.sha,
			options,
		)
		if err != nil {
			return report.apiError(ctx, "list release checks", err)
		}

		for _, run := range runs.CheckRuns {
			if run.GetExternalID() == report.key {
				report.check = releaseRecord{
					id:    run.GetID(),
					state: deploymentState(run.GetStatus()),
					url:   run.GetDetailsURL(),
				}

				return nil
			}
		}

		if response.NextPage == 0 {
			return nil
		}

		options.Page = response.NextPage
	}
}

func checkResult(state deploymentState) (string, *string) {
	switch state {
	case deployQueued, deployRunning:
		return string(state), nil
	case deployInactive:
		return workflowCompletedStatus, new("skipped")
	case deployError:
		return workflowCompletedStatus, new("failure")
	default:
		return workflowCompletedStatus, new(string(state))
	}
}

func (report *releaseReport) publishCheck(
	ctx context.Context,
	state deploymentState,
	url string,
) error {
	if report.check.id == 0 {
		if err := report.findCheck(ctx); err != nil {
			return err
		}
	}

	if !report.check.needsUpdate(state, url) {
		return nil
	}

	status, conclusion := checkResult(state)
	var result *github.CheckRun
	var err error
	if report.check.id == 0 {
		result, _, err = report.api.Checks.CreateCheckRun(
			ctx,
			report.owner,
			report.repo,
			github.CreateCheckRunOptions{
				Name:       report.checkName(),
				HeadSHA:    report.sha,
				ExternalID: &report.key,
				Status:     &status,
				Conclusion: conclusion,
				DetailsURL: &url,
			},
		)
	} else {
		result, _, err = report.api.Checks.UpdateCheckRun(
			ctx,
			report.owner,
			report.repo,
			report.check.id,
			github.UpdateCheckRunOptions{
				Name:       report.checkName(),
				Status:     &status,
				Conclusion: conclusion,
				DetailsURL: &url,
			},
		)
	}

	if err != nil {
		return report.apiError(ctx, "publish release check", err)
	}

	if result.GetID() == 0 {
		return errReleaseRecord
	}

	report.check = releaseRecord{id: result.GetID(), state: deploymentState(status), url: url}

	return nil
}

func (report *releaseReport) findDeployment(ctx context.Context) error {
	options := &github.DeploymentsListOptions{
		SHA:         report.sha,
		Environment: report.environment,
	}
	options.PerPage = githubStatusesPerPage

	for {
		deployments, response, err := report.api.Repositories.ListDeployments(
			ctx,
			report.owner,
			report.repo,
			options,
		)
		if err != nil {
			return report.apiError(ctx, "list release deployments", err)
		}

		for _, deployment := range deployments {
			var payload releasePayload
			if json.Unmarshal(deployment.Payload, &payload) == nil &&
				payload.Attempt == report.key {
				return report.loadDeployment(ctx, deployment.GetID())
			}
		}

		if response.NextPage == 0 {
			return nil
		}

		options.Page = response.NextPage
	}
}

func (report *releaseReport) loadDeployment(ctx context.Context, deploymentID int64) error {
	statuses, _, err := report.api.Repositories.ListDeploymentStatuses(
		ctx,
		report.owner,
		report.repo,
		deploymentID,
		&github.ListOptions{PerPage: 1},
	)
	if err != nil {
		return report.apiError(ctx, "read deployment status", err)
	}

	report.deployment.id = deploymentID
	if len(statuses) > 0 {
		report.deployment.state = deploymentState(statuses[0].GetState())
		report.deployment.url = statuses[0].GetLogURL()
	}

	return nil
}

func (report *releaseReport) ensureDeployment(ctx context.Context) error {
	if err := report.findDeployment(ctx); err != nil {
		return err
	}

	if report.deployment.id != 0 {
		return nil
	}

	deployment, _, err := report.api.Repositories.CreateDeployment(
		ctx,
		report.owner,
		report.repo,
		github.DeploymentRequest{
			Ref:                   report.sha,
			Environment:           &report.environment,
			AutoMerge:             new(false),
			RequiredContexts:      []string{},
			ProductionEnvironment: new(report.environment == "production"),
			Payload:               releasePayload{Attempt: report.key},
		},
	)
	if err != nil {
		return report.apiError(ctx, "create release deployment", err)
	}

	if deployment.GetID() == 0 {
		return errReleaseRecord
	}

	report.deployment.id = deployment.GetID()

	return nil
}

func (report *releaseReport) publishDeployment(
	ctx context.Context,
	state deploymentState,
	url string,
) error {
	if report.deployment.id == 0 {
		if err := report.ensureDeployment(ctx); err != nil {
			return err
		}
	}

	if !report.deployment.needsUpdate(state, url) {
		return nil
	}

	_, _, err := report.api.Repositories.CreateDeploymentStatus(
		ctx,
		report.owner,
		report.repo,
		report.deployment.id,
		github.DeploymentStatusRequest{
			State:        string(state),
			LogURL:       &url,
			AutoInactive: new(state == "success"),
		},
	)
	if err != nil {
		return report.apiError(ctx, "publish deployment status", err)
	}

	report.deployment.state = state
	report.deployment.url = url

	return nil
}

func (report *releaseReport) apiError(ctx context.Context, operation string, err error) error {
	slog.ErrorContext(
		ctx,
		operation,
		"repository",
		report.repo,
		"environment",
		report.environment,
		"err",
		err,
	)

	return fmt.Errorf("%s: %w", operation, err)
}
