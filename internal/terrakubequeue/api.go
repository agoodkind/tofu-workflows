package terrakubequeue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/google/uuid"
)

const (
	httpPathSeparator        = "/"
	jobQueryPrefix           = jobAPIPath + "?"
	httpsScheme              = "https"
	workspaceType            = "workspace"
	jobCommentPrefix         = "deployment-main-"
	jobViaGitHubActions      = "GitHub Actions"
	organizationAPIPath      = "/organization/"
	jobAPIPath               = "/job"
	jobByIDPathFormat        = jobAPIPath + "/%s"
	workspaceAPIPath         = "/workspace/"
	jobFilterParameter       = "filter[job]"
	jobFilterFormat          = "workspace.id==%s;comments==%s;templateReference==%s"
	workspaceJobFilterFormat = "workspace.id==%s;templateReference==%s"
	waitingJobFilterFormat   = "workspace.id==%s;templateReference==%s;status==%s"
	acceptHeader             = "Accept"
	contentTypeHeader        = "Content-Type"
	authorizationHeader      = "Authorization"
	bearerPrefix             = "Bearer "
	deploymentAudience       = "terrakube-deploy"
	planAudience             = "terrakube-plan"
	mediaType                = "application/vnd.api+json"
	jobType                  = "job"
	mainBranchName           = "main"
	decimalBase              = 10
	jobIDBitSize             = 64
	maxStepOutputReadBytes   = 4 << 20
	maxGetAttempts           = 4
	defaultRetryBaseDelay    = 500 * time.Millisecond
)

type apiClient struct {
	BaseURL      string
	Organization string
	Workspace    string
	Template     string
	Audience     string
	Token        func(context.Context, string) (string, error)
	Client       *http.Client
	RetryDelay   func(int) time.Duration
}

type jobStep struct {
	ID     string
	Name   string
	Status string
	Output string
}

func isCanonicalUUID(value string) bool {
	parsed, err := uuid.Parse(value)

	return err == nil && parsed.String() == value
}

func validJobID(jobID string) bool {
	number, err := strconv.ParseUint(jobID, decimalBase, jobIDBitSize)

	return err == nil && number > 0 && strconv.FormatUint(number, decimalBase) == jobID
}

func apiOriginEndpoint(baseURL, endpointPath string) (string, error) {
	endpoint, err := url.Parse(baseURL)
	if err != nil {
		slog.Error("parse Terrakube origin", "err", err)

		return "", fmt.Errorf("parse Terrakube origin: %w", err)
	}

	endpoint.Path = endpointPath
	endpoint.RawPath = ""
	endpoint.RawQuery = ""
	endpoint.Fragment = ""

	return endpoint.String(), nil
}

type identifier struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

type attributes struct {
	DispatchLastError               string           `json:"dispatchLastError,omitempty"`
	UpdatedDate                     json.RawMessage  `json:"updatedDate,omitempty"`
	Via                             string           `json:"via,omitempty"`
	Comments                        string           `json:"comments,omitempty"`
	Template                        string           `json:"templateReference,omitempty"`
	Status                          reconcile.Status `json:"status,omitempty"`
	Source                          string           `json:"source,omitempty"`
	Branch                          string           `json:"branch,omitempty"`
	OverrideBranch                  string           `json:"overrideBranch,omitempty"`
	DefaultTemplate                 string           `json:"defaultTemplate,omitempty"`
	RestrictApplyToConfiguredBranch bool             `json:"restrictApplyToConfiguredBranch,omitempty"`
	Commit                          string           `json:"commitId,omitempty"`
	Name                            string           `json:"name,omitempty"`
	Output                          string           `json:"output,omitempty"`
}

type resource struct {
	identifier

	Attributes    attributes `json:"attributes"`
	Relationships struct {
		Workspace struct {
			Data identifier `json:"data"`
		} `json:"workspace"`
	} `json:"relationships"`
}

type envelope[T resource | []resource] struct {
	Data T `json:"data"`
}

type jobStatusPatch struct {
	Type       string     `json:"type"`
	ID         string     `json:"id"`
	Attributes attributes `json:"attributes"`
}

type jobStatusPatchEnvelope struct {
	Data jobStatusPatch `json:"data"`
}

func request[T resource | []resource](
	ctx context.Context,
	client apiClient,
	method string,
	suffix string,
	body io.Reader,
	output *envelope[T],
) error {
	endpoint := strings.TrimRight(
		client.BaseURL,
		httpPathSeparator,
	) + organizationAPIPath + client.Organization + suffix

	res, err := client.doWithRetry(
		ctx,
		method,
		func() (*http.Response, error) {
			req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
			if err != nil {
				slog.ErrorContext(ctx, "create Terrakube request", "error", err)

				return nil, fmt.Errorf("prepare job API request: %w", err)
			}

			if err := client.authorize(ctx, req); err != nil {
				return nil, err
			}

			req.Header.Set(acceptHeader, mediaType)
			if body != nil {
				req.Header.Set(contentTypeHeader, mediaType)
			}

			res, err := client.Client.Do(req)
			if err != nil {
				return nil, fmt.Errorf("send job API request: %w", err)
			}

			return res, nil
		},
	)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf(
			"%w: Terrakube %s job request returned %s",
			reconcile.ErrQueue,
			method,
			res.Status,
		)
	}

	if output == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}

	if err := json.NewDecoder(res.Body).Decode(output); err != nil {
		return fmt.Errorf("decode job API response: %w", err)
	}

	return nil
}

func (client apiClient) Submit(ctx context.Context, sha string) (string, error) {
	created, err := client.submitRecord(ctx, client.job(sha))
	if err != nil {
		return "", err
	}

	return created.ID, nil
}

func (client apiClient) SubmitCommit(ctx context.Context, sha string) (string, error) {
	record := client.job(sha)
	record.Attributes.Commit = sha

	created, err := client.submitRecord(ctx, record)
	if err != nil {
		return "", err
	}

	return created.ID, nil
}

func (client apiClient) Lookup(ctx context.Context, sha string) ([]reconcile.Job, error) {
	target := canonicalCommit(sha)
	if target == "" {
		return client.lookupByComment(ctx, jobCommentPrefix+sha)
	}

	all, err := client.listApplyJobs(ctx)
	if err != nil {
		return nil, err
	}

	var matched []reconcile.Job

	for _, job := range all {
		if job.Commit == target {
			matched = append(matched, job)
		}
	}

	return matched, nil
}

func (client apiClient) listApplyJobs(ctx context.Context) ([]reconcile.Job, error) {
	return client.templateJobs(ctx)
}

func (client apiClient) listWaitingApprovalPlanJobs(
	ctx context.Context,
	planTemplateID string,
) ([]reconcile.Job, error) {
	if !isCanonicalUUID(planTemplateID) || planTemplateID == client.Template {
		return nil, nil
	}

	query := url.Values{}
	query.Set(
		jobFilterParameter,
		fmt.Sprintf(
			waitingJobFilterFormat,
			client.Workspace,
			planTemplateID,
			reconcile.StatusWaitingApproval,
		),
	)

	var response envelope[[]resource]
	if err := request(
		ctx,
		client,
		http.MethodGet,
		jobQueryPrefix+query.Encode(),
		nil,
		&response,
	); err != nil {
		return nil, err
	}

	jobs := make([]reconcile.Job, 0, len(response.Data))
	for _, record := range response.Data {
		if record.Type != jobType || !validJobID(record.ID) ||
			record.Attributes.Template != planTemplateID ||
			record.Attributes.Status != reconcile.StatusWaitingApproval ||
			record.Relationships.Workspace.Data.ID != client.Workspace {
			continue
		}

		jobs = append(
			jobs,
			reconcile.Job{
				ID:     record.ID,
				Status: record.Attributes.Status,
				Commit: resolveApplyJobCommit(record.Attributes),
			},
		)
	}

	return jobs, nil
}

func (client apiClient) rejectJob(ctx context.Context, jobID string) error {
	if !validJobID(jobID) {
		return errUnexpectedJob
	}

	payload := jobStatusPatchEnvelope{
		Data: jobStatusPatch{
			Type:       jobType,
			ID:         jobID,
			Attributes: attributes{Status: reconcile.StatusRejected},
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		slog.ErrorContext(ctx, "encode Terrakube job rejection", "job", jobID, "err", err)

		return fmt.Errorf("encode job rejection: %w", err)
	}

	return request[resource](
		ctx,
		client,
		http.MethodPatch,
		fmt.Sprintf(jobByIDPathFormat, jobID),
		bytes.NewReader(data),
		nil,
	)
}

func (client apiClient) templateJobs(ctx context.Context) ([]reconcile.Job, error) {
	query := url.Values{}
	query.Set(
		jobFilterParameter,
		fmt.Sprintf(workspaceJobFilterFormat, client.Workspace, client.Template),
	)
	var response envelope[[]resource]
	if err := request(
		ctx,
		client,
		http.MethodGet,
		jobQueryPrefix+query.Encode(),
		nil,
		&response,
	); err != nil {
		return nil, err
	}

	jobs := make([]reconcile.Job, 0, len(response.Data))

	for _, record := range response.Data {
		if record.Type != jobType || record.ID == "" ||
			record.Attributes.Template != client.Template ||
			record.Relationships.Workspace.Data.ID != client.Workspace {
			return nil, errUnexpectedJob
		}

		if record.Attributes.OverrideBranch != "" &&
			record.Attributes.OverrideBranch != mainBranchName {
			continue
		}

		jobs = append(
			jobs,
			reconcile.Job{
				ID:     record.ID,
				Status: record.Attributes.Status,
				Commit: resolveApplyJobCommit(record.Attributes),
			},
		)
	}

	return jobs, nil
}

func resolveApplyJobCommit(attrs attributes) string {
	if commit := canonicalCommit(attrs.Commit); commit != "" {
		return commit
	}

	if suffix, ok := strings.CutPrefix(attrs.Comments, jobCommentPrefix); ok {
		return canonicalCommit(suffix)
	}

	return ""
}

func (client apiClient) submitPlanJob(
	ctx context.Context,
	comment string,
	branch string,
	sha string,
) (reconcile.Job, error) {
	var record resource
	record.Type = jobType
	record.Attributes = attributes{
		Comments:       comment,
		Template:       client.Template,
		OverrideBranch: branch,
		Commit:         sha,
	}
	record.Relationships.Workspace.Data = identifier{Type: workspaceType, ID: client.Workspace}

	return client.submitRecord(ctx, record)
}

func (client apiClient) lookupByComment(
	ctx context.Context,
	comment string,
) ([]reconcile.Job, error) {
	query := url.Values{}
	query.Set(
		jobFilterParameter,
		fmt.Sprintf(jobFilterFormat, client.Workspace, comment, client.Template),
	)
	var response envelope[[]resource]
	if err := request(
		ctx,
		client,
		http.MethodGet,
		jobQueryPrefix+query.Encode(),
		nil,
		&response,
	); err != nil {
		return nil, err
	}

	jobs := make([]reconcile.Job, 0, len(response.Data))

	for _, record := range response.Data {
		if record.Type != jobType || record.ID == "" ||
			record.Attributes.Comments != comment ||
			record.Attributes.Template != client.Template ||
			record.Relationships.Workspace.Data.ID != client.Workspace {
			return nil, errUnexpectedJob
		}

		jobs = append(
			jobs,
			reconcile.Job{
				ID:     record.ID,
				Status: record.Attributes.Status,
				Commit: record.Attributes.Commit,
			},
		)
	}

	return jobs, nil
}

type jobSnapshot struct {
	ID                string
	Status            reconcile.Status
	Commit            string
	DispatchLastError string
	UpdatedDate       json.RawMessage
}

func (client apiClient) getJob(ctx context.Context, jobID string) (jobSnapshot, error) {
	if !validJobID(jobID) {
		return jobSnapshot{}, errUnexpectedJob
	}

	var response envelope[resource]
	if err := request(
		ctx,
		client,
		http.MethodGet,
		fmt.Sprintf(jobByIDPathFormat, jobID),
		nil,
		&response,
	); err != nil {
		return jobSnapshot{}, err
	}

	if response.Data.Type != jobType || response.Data.ID != jobID {
		return jobSnapshot{}, errUnexpectedJob
	}

	return jobSnapshot{
		ID:                response.Data.ID,
		DispatchLastError: response.Data.Attributes.DispatchLastError,
		UpdatedDate:       response.Data.Attributes.UpdatedDate,
		Status:            response.Data.Attributes.Status,
		Commit:            response.Data.Attributes.Commit,
	}, nil
}

func (client apiClient) listJobSteps(ctx context.Context, jobID string) ([]jobStep, error) {
	if !validJobID(jobID) {
		return nil, errUnexpectedJob
	}

	var response envelope[[]resource]
	if err := request(
		ctx,
		client,
		http.MethodGet,
		fmt.Sprintf(jobStepsPathFormat, jobID),
		nil,
		&response,
	); err != nil {
		return nil, err
	}

	steps := make([]jobStep, 0, len(response.Data))

	for _, record := range response.Data {
		if record.Type != stepType || !isCanonicalUUID(record.ID) {
			return nil, errUnexpectedJob
		}

		steps = append(
			steps,
			jobStep{
				ID:     record.ID,
				Name:   record.Attributes.Name,
				Status: string(record.Attributes.Status),
				Output: record.Attributes.Output,
			},
		)
	}

	return steps, nil
}

func (client apiClient) readStepOutput(
	ctx context.Context,
	jobID string,
	stepID string,
) (string, error) {
	if !validJobID(jobID) || !isCanonicalUUID(stepID) {
		return "", errUnexpectedJob
	}

	endpoint, err := apiOriginEndpoint(
		client.BaseURL,
		fmt.Sprintf(stepOutputPathFormat, client.Organization, jobID, stepID),
	)
	if err != nil {
		return "", err
	}

	res, err := client.doWithRetry(
		ctx,
		http.MethodGet,
		func() (*http.Response, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				slog.ErrorContext(
					ctx,
					"prepare step output request",
					"job",
					jobID,
					"step",
					stepID,
					"err",
					err,
				)

				return nil, fmt.Errorf("prepare step output request: %w", err)
			}

			if err := client.authorize(ctx, req); err != nil {
				return nil, err
			}

			res, err := client.Client.Do(req)
			if err != nil {
				slog.ErrorContext(ctx, "read step output", "job", jobID, "step", stepID, "err", err)

				return nil, fmt.Errorf("read step output: %w", err)
			}

			return res, nil
		},
	)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return "", nil
	}

	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		slog.ErrorContext(
			ctx,
			"Terrakube step output returned error status",
			"job",
			jobID,
			"step",
			stepID,
			"status",
			res.Status,
			"err",
			reconcile.ErrQueue,
		)

		return "", fmt.Errorf(
			"%w: Terrakube step output request returned %s",
			reconcile.ErrQueue,
			res.Status,
		)
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, maxStepOutputReadBytes))
	if err != nil {
		slog.ErrorContext(ctx, "read step output body", "job", jobID, "step", stepID, "err", err)

		return "", fmt.Errorf("read step output body: %w", err)
	}

	return string(data), nil
}

func (client apiClient) submitRecord(
	ctx context.Context,
	record resource,
) (reconcile.Job, error) {
	record.Attributes.Via = jobViaGitHubActions

	data, err := json.Marshal(envelope[resource]{Data: record})
	if err != nil {
		slog.ErrorContext(ctx, "encode Terrakube job", "error", err)

		return reconcile.Job{}, fmt.Errorf("encode job: %w", err)
	}

	var response envelope[resource]
	if err := request(
		ctx,
		client,
		http.MethodPost,
		jobAPIPath,
		bytes.NewReader(data),
		&response,
	); err != nil {
		return reconcile.Job{}, err
	}

	if response.Data.Type != jobType || response.Data.ID == "" {
		return reconcile.Job{}, errMissingJob
	}

	status := response.Data.Attributes.Status
	if status == "" {
		status = reconcile.StatusPending
	}

	return reconcile.Job{
		ID:     response.Data.ID,
		Status: status,
		Commit: response.Data.Attributes.Commit,
	}, nil
}

func (client apiClient) validate() error {
	u, err := url.Parse(client.BaseURL)
	if err != nil || u.Scheme != httpsScheme || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" ||
		u.Fragment != "" {
		return errAPIURL
	}

	if !isCanonicalUUID(client.Organization) || !isCanonicalUUID(client.Workspace) ||
		!isCanonicalUUID(client.Template) ||
		client.Token == nil {
		return errMissingAPISettings
	}

	return nil
}

func (client apiClient) job(sha string) resource {
	var record resource
	record.Type = jobType
	record.Attributes = attributes{Comments: jobCommentPrefix + sha, Template: client.Template}
	record.Relationships.Workspace.Data = identifier{Type: workspaceType, ID: client.Workspace}

	return record
}

func (client apiClient) verifyWorkspace(ctx context.Context, branch, expectedOrigin string) error {
	var response envelope[resource]
	if err := request(
		ctx,
		client,
		http.MethodGet,
		workspaceAPIPath+client.Workspace,
		nil,
		&response,
	); err != nil {
		return err
	}

	workspace := response.Data.Attributes
	if response.Data.Type != workspaceType || response.Data.ID != client.Workspace ||
		workspace.Branch != branch ||
		!workspace.RestrictApplyToConfiguredBranch ||
		workspace.DefaultTemplate != client.Template {
		return errWorkspacePolicy
	}

	if !matchesPromotionRepository(workspace.Source, expectedOrigin) {
		return errWorkspaceSource
	}

	return nil
}

func (client apiClient) verifyDirectWorkspace(
	ctx context.Context,
	expectedOrigin string,
	expectedDefaultTemplate string,
) error {
	var response envelope[resource]
	if err := request(
		ctx,
		client,
		http.MethodGet,
		workspaceAPIPath+client.Workspace,
		nil,
		&response,
	); err != nil {
		return err
	}

	workspace := response.Data.Attributes
	if response.Data.Type != workspaceType || response.Data.ID != client.Workspace ||
		workspace.Branch != mainBranchName ||
		workspace.RestrictApplyToConfiguredBranch ||
		(expectedDefaultTemplate != "" && workspace.DefaultTemplate != expectedDefaultTemplate) {
		return errDirectWorkspacePolicy
	}

	if !matchesPromotionRepository(workspace.Source, expectedOrigin) {
		return errWorkspaceSource
	}

	return nil
}

func matchesPromotionRepository(actual, expected string) bool {
	return expected != "" && (actual == expected || actual == expected+gitRepositorySuffix)
}

var (
	errAPIURL             = errors.New("configure an HTTPS API base URL")
	errDashboardURL       = errors.New("configure an HTTP or HTTPS dashboard URL")
	errMissingAPISettings = errors.New(
		"configure organization, workspace and template UUIDs and GitHub OIDC",
	)
	errMissingJob            = errors.New("job API did not return a job")
	errUnexpectedJob         = errors.New("job API returned a job outside the requested submission")
	errWorkspacePolicy       = errors.New("workspace branch or deployment template does not match")
	errDirectWorkspacePolicy = errors.New(
		"workspace must track main with the configured template and allow commit-pinned runs",
	)
	errWorkspaceSource = errors.New(
		"workspace must use the GitHub repository selected by the deployment job",
	)
)

func (client apiClient) authorize(ctx context.Context, req *http.Request) error {
	audience := client.Audience
	if audience == "" {
		audience = deploymentAudience
	}

	token, err := client.Token(ctx, audience)
	if err != nil || token == "" {
		return errOIDC
	}

	req.Header.Set(authorizationHeader, bearerPrefix+token)

	return nil
}

func (client apiClient) retryDelay(attempt int) time.Duration {
	if client.RetryDelay != nil {
		return client.RetryDelay(attempt)
	}

	return defaultRetryBaseDelay << attempt
}

func (client apiClient) doWithRetry(
	ctx context.Context,
	method string,
	send func() (*http.Response, error),
) (*http.Response, error) {
	maxAttempts := 1
	if method == http.MethodGet {
		maxAttempts = maxGetAttempts
	}

	for attempt := range maxAttempts {
		res, err := send()
		if err != nil {
			return nil, err
		}

		if attempt == maxAttempts-1 || !isTransientGatewayStatus(res.StatusCode) {
			return res, nil
		}

		_ = res.Body.Close()

		if err := waitRetryDelay(ctx, client.retryDelay(attempt)); err != nil {
			return nil, err
		}
	}

	return nil, reconcile.ErrQueue
}

func isTransientGatewayStatus(statusCode int) bool {
	return statusCode == http.StatusBadGateway ||
		statusCode == http.StatusServiceUnavailable ||
		statusCode == http.StatusGatewayTimeout
}

func waitRetryDelay(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(ctx, "retry wait cancelled", "err", err)

			return fmt.Errorf("wait before retrying Terrakube request: %w", err)
		}

		return nil
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		err := ctx.Err()
		slog.WarnContext(ctx, "retry wait cancelled", "err", err)

		return fmt.Errorf("wait before retrying Terrakube request: %w", err)
	case <-timer.C:
		return nil
	}
}

var errOIDC = errors.New("GitHub did not issue a Terrakube deployment identity token")
