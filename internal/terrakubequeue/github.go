package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/go-github/v93/github"
)

const (
	githubUserAgentValue       = "tofu-workflows"
	githubCommentsPerPage      = 100
	githubStatusesPerPage      = 100
	githubMaxCommentPages      = 100
	githubClosedState          = "closed"
	githubOpenState            = "open"
	githubHeadSeparator        = ":"
	gitHeadsPrefix             = "heads/"
	gitRefsHeadsPrefix         = "refs/heads/"
	commitStatusContext        = "terrakube/apply"
	commitStatusPending        = "pending"
	commitStatusSuccess        = "success"
	commitStatusFailure        = "failure"
	commitStatusMaxDescription = 140
	workflowCompletedStatus    = "completed"
	workflowDispatchEvent      = "workflow_dispatch"
)

var (
	errMissingGitHubToken = errors.New(
		githubAuthEnv + " is required for GitHub API requests",
	)
	errInvalidGitHubAPIURL       = errors.New(githubAPIURLEnv + " must be an HTTP or HTTPS URL")
	errReleaseManifestNotFile    = errors.New("release manifest path is not a regular file")
	errReleaseManifestMissingSHA = errors.New(
		"release manifest response did not include a blob SHA",
	)
	errCommentPageLimit = errors.New("GitHub returned too many comment pages")
	errMissingRefSHA    = errors.New("branch reference did not include an object SHA")
)

type githubClient struct {
	owner string
	repo  string
	api   *github.Client
}

func newGitHubClient(
	env func(string) string,
	repository string,
	httpClient *http.Client,
) (githubClient, error) {
	token := strings.TrimSpace(resolveSetting(env(githubAuthEnv), env(ghAuthEnv)))

	return newGitHubClientWithToken(env, repository, token, httpClient)
}

func newGitHubClientWithToken(
	env func(string) string,
	repository string,
	token string,
	httpClient *http.Client,
) (githubClient, error) {
	owner, repo, hasSlash := strings.Cut(repository, repoPathSeparator)
	if !hasSlash || owner == "" || repo == "" {
		return githubClient{}, errSubmitRepository
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return githubClient{}, errMissingGitHubToken
	}

	opts := []github.ClientOptionsFunc{
		github.WithAuthToken(token),
		github.WithUserAgent(githubUserAgentValue),
	}
	if httpClient != nil {
		opts = append(opts, github.WithHTTPClient(httpClient))
	}

	baseURL := strings.TrimSpace(env(githubAPIURLEnv))
	if baseURL != "" {
		if !validHTTPURL(baseURL) {
			return githubClient{}, errInvalidGitHubAPIURL
		}

		normalized := strings.TrimRight(baseURL, httpPathSeparator) + httpPathSeparator
		opts = append(opts, github.WithURLs(&normalized, nil))
	}

	api, err := github.NewClient(opts...)
	if err != nil {
		slog.Error("create GitHub client", "err", err)

		return githubClient{}, fmt.Errorf("create GitHub client: %w", err)
	}

	return githubClient{
		owner: owner,
		repo:  repo,
		api:   api,
	}, nil
}

func (client githubClient) findMergedPR(
	ctx context.Context,
	sha string,
) (int, bool, error) {
	pulls, _, err := client.api.PullRequests.ListPullRequestsWithCommit(
		ctx,
		client.owner,
		client.repo,
		sha,
		&github.ListOptions{PerPage: githubCommentsPerPage},
	)
	if err != nil {
		slog.ErrorContext(ctx, "list pull requests for commit", "commit", sha, "err", err)

		return 0, false, fmt.Errorf("list pull requests for commit %s: %w", sha, err)
	}

	number, ok := selectMergedPR(pulls, sha)

	return number, ok, nil
}

func selectMergedPR(pulls []*github.PullRequest, sha string) (int, bool) {
	for _, pull := range pulls {
		if pull.GetNumber() > 0 && strings.EqualFold(pull.GetMergeCommitSHA(), sha) &&
			isMergedPR(pull) {
			return pull.GetNumber(), true
		}
	}

	for _, pull := range pulls {
		if pull.GetNumber() > 0 && strings.EqualFold(pull.GetMergeCommitSHA(), sha) &&
			pull.GetState() == githubClosedState {
			return pull.GetNumber(), true
		}
	}

	for _, pull := range pulls {
		if pull.GetNumber() > 0 && isMergedPR(pull) {
			return pull.GetNumber(), true
		}
	}

	for _, pull := range pulls {
		if pull.GetNumber() > 0 && pull.GetState() == githubClosedState {
			return pull.GetNumber(), true
		}
	}

	return 0, false
}

func isMergedPR(pull *github.PullRequest) bool {
	return pull.MergedAt != nil && !pull.MergedAt.IsZero()
}

func (client githubClient) findStickyComment(
	ctx context.Context,
	prNumber int,
	marker string,
) (int64, bool, error) {
	var commentID int64

	err := client.visitComments(
		ctx,
		prNumber,
		func(comment *github.IssueComment) bool {
			if !strings.HasPrefix(comment.GetBody(), marker) {
				return true
			}

			commentID = comment.GetID()

			return false
		},
	)

	return commentID, commentID != 0, err
}

func (client githubClient) visitComments(
	ctx context.Context,
	prNumber int,
	visit func(*github.IssueComment) bool,
) error {
	page := 1

	for range githubMaxCommentPages {
		comments, resp, err := client.api.Issues.ListComments(
			ctx,
			client.owner,
			client.repo,
			prNumber,
			&github.IssueListCommentsOptions{
				PerPage: githubCommentsPerPage,
				Page:    page,
			},
		)
		if err != nil {
			slog.ErrorContext(ctx, "list GitHub issue comments", "pr", prNumber, "err", err)

			return fmt.Errorf("list GitHub issue comments on PR #%d: %w", prNumber, err)
		}

		for _, comment := range comments {
			if !visit(comment) {
				return nil
			}
		}

		if resp == nil || resp.NextPage == 0 {
			return nil
		}

		page = resp.NextPage
	}

	return fmt.Errorf("list comments on PR #%d: %w", prNumber, errCommentPageLimit)
}

func (client githubClient) hasLabel(
	ctx context.Context,
	prNumber int,
	target string,
) (bool, error) {
	page := 1

	for range githubMaxCommentPages {
		labels, resp, err := client.api.Issues.ListLabelsByIssue(
			ctx,
			client.owner,
			client.repo,
			prNumber,
			&github.ListOptions{
				PerPage: githubCommentsPerPage,
				Page:    page,
			},
		)
		if err != nil {
			slog.ErrorContext(ctx, "list GitHub issue labels", "pr", prNumber, "err", err)

			return false, fmt.Errorf("list GitHub issue labels on PR #%d: %w", prNumber, err)
		}

		for _, label := range labels {
			if strings.EqualFold(label.GetName(), target) {
				return true, nil
			}
		}

		if resp == nil || resp.NextPage == 0 {
			return false, nil
		}

		page = resp.NextPage
	}

	return false, nil
}

func (client githubClient) upsertStickyComment(
	ctx context.Context,
	prNumber int,
	existingID int64,
	body string,
) (int64, error) {
	comment := github.IssueCommentRequest{Body: body}
	if existingID != 0 {
		if _, _, err := client.api.Issues.UpdateComment(
			ctx,
			client.owner,
			client.repo,
			existingID,
			comment,
		); err != nil {
			slog.ErrorContext(ctx, "update GitHub issue comment", "comment", existingID, "err", err)

			return 0, fmt.Errorf("update GitHub issue comment %d: %w", existingID, err)
		}

		return existingID, nil
	}

	created, _, err := client.api.Issues.CreateComment(
		ctx,
		client.owner,
		client.repo,
		prNumber,
		comment,
	)
	if err != nil {
		slog.ErrorContext(ctx, "create GitHub issue comment", "pr", prNumber, "err", err)

		return 0, fmt.Errorf("create GitHub issue comment on PR #%d: %w", prNumber, err)
	}

	return created.GetID(), nil
}

func (client githubClient) getFileContent(
	ctx context.Context,
	filePath string,
	ref string,
) (string, string, bool, error) {
	fileContent, _, resp, err := client.api.Repositories.GetContents(
		ctx,
		client.owner,
		client.repo,
		filePath,
		&github.RepositoryContentGetOptions{Ref: ref},
	)
	if err != nil {
		if isGitHubStatus(err, resp, http.StatusNotFound) {
			return "", "", false, nil
		}

		slog.ErrorContext(ctx, "read repository file", "path", filePath, "ref", ref, "err", err)

		return "", "", false, fmt.Errorf("read %s on %s: %w", filePath, ref, err)
	}

	if fileContent == nil {
		return "", "", false, fmt.Errorf("%w: %s on %s", errReleaseManifestNotFile, filePath, ref)
	}

	decoded, err := fileContent.GetContent()
	if err != nil {
		slog.ErrorContext(ctx, "decode repository file", "path", filePath, "ref", ref, "err", err)

		return "", "", false, fmt.Errorf("decode %s on %s: %w", filePath, ref, err)
	}

	sha := fileContent.GetSHA()
	if sha == "" {
		return "", "", false, fmt.Errorf(
			"%w: %s on %s",
			errReleaseManifestMissingSHA,
			filePath,
			ref,
		)
	}

	return decoded, sha, true, nil
}

func (client githubClient) updateFileContent(
	ctx context.Context,
	filePath string,
	branch string,
	blobSHA string,
	message string,
	content []byte,
) error {
	_, _, err := client.api.Repositories.UpdateFile(
		ctx,
		client.owner,
		client.repo,
		filePath,
		&github.RepositoryContentFileOptions{
			Message: &message,
			Content: content,
			SHA:     &blobSHA,
			Branch:  &branch,
		},
	)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"update repository file",
			"path",
			filePath,
			"branch",
			branch,
			"err",
			err,
		)

		return fmt.Errorf("update %s on %s: %w", filePath, branch, err)
	}

	return nil
}

func (client githubClient) getBranchSHA(
	ctx context.Context,
	branch string,
) (string, bool, error) {
	ref, resp, err := client.api.Git.GetRef(ctx, client.owner, client.repo, gitHeadsPrefix+branch)
	if err != nil {
		if isGitHubStatus(err, resp, http.StatusNotFound) {
			return "", false, nil
		}

		slog.ErrorContext(ctx, "get Git branch reference", "branch", branch, "err", err)

		return "", false, fmt.Errorf("get branch %s: %w", branch, err)
	}

	sha := ref.GetObject().GetSHA()
	if sha == "" {
		return "", false, fmt.Errorf("%w: %s", errMissingRefSHA, branch)
	}

	return sha, true, nil
}

func (client githubClient) createBranch(ctx context.Context, branch, sha string) error {
	_, _, err := client.api.Git.CreateRef(
		ctx,
		client.owner,
		client.repo,
		github.CreateRef{
			Ref: gitRefsHeadsPrefix + branch,
			SHA: sha,
		},
	)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"create Git branch reference",
			"branch",
			branch,
			"sha",
			sha,
			"err",
			err,
		)

		return fmt.Errorf("create branch %s at %s: %w", branch, sha, err)
	}

	return nil
}

func (client githubClient) updateBranch(
	ctx context.Context,
	branch string,
	sha string,
	force bool,
) (bool, error) {
	_, resp, err := client.api.Git.UpdateRef(
		ctx,
		client.owner,
		client.repo,
		gitHeadsPrefix+branch,
		github.UpdateRef{
			SHA:   sha,
			Force: &force,
		},
	)
	if err != nil {
		if !force && isGitHubStatus(err, resp, http.StatusUnprocessableEntity) {
			return false, nil
		}

		slog.ErrorContext(
			ctx,
			"update Git branch reference",
			"branch",
			branch,
			"sha",
			sha,
			"force",
			force,
			"err",
			err,
		)

		return false, fmt.Errorf("update branch %s to %s: %w", branch, sha, err)
	}

	return true, nil
}

func (client githubClient) findOpenPR(
	ctx context.Context,
	headBranch string,
	baseBranch string,
) (*github.PullRequest, bool, error) {
	pulls, _, err := client.api.PullRequests.List(
		ctx,
		client.owner,
		client.repo,
		&github.PullRequestListOptions{
			State:   githubOpenState,
			Head:    client.owner + githubHeadSeparator + headBranch,
			Base:    baseBranch,
			PerPage: githubCommentsPerPage,
		},
	)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"list open pull requests",
			"head",
			headBranch,
			"base",
			baseBranch,
			"err",
			err,
		)

		return nil, false, fmt.Errorf(
			"list open pull requests from %s into %s: %w",
			headBranch,
			baseBranch,
			err,
		)
	}

	if len(pulls) == 0 {
		return nil, false, nil
	}

	return pulls[0], true, nil
}

func (client githubClient) createPR(
	ctx context.Context,
	title string,
	headBranch string,
	baseBranch string,
	body string,
) (*github.PullRequest, error) {
	created, _, err := client.api.PullRequests.Create(
		ctx,
		client.owner,
		client.repo,
		github.CreatePullRequest{
			Title: &title,
			Head:  headBranch,
			Base:  baseBranch,
			Body:  &body,
		},
	)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"create pull request",
			"head",
			headBranch,
			"base",
			baseBranch,
			"err",
			err,
		)

		return nil, fmt.Errorf(
			"create pull request from %s into %s: %w",
			headBranch,
			baseBranch,
			err,
		)
	}

	return created, nil
}

func isGitHubStatus(err error, resp *github.Response, statusCode int) bool {
	if resp != nil && resp.StatusCode == statusCode {
		return true
	}

	var apiErr *github.ErrorResponse
	if errors.As(err, &apiErr) && apiErr.Response != nil {
		return apiErr.Response.StatusCode == statusCode
	}

	return false
}

func (client githubClient) createCommitStatus(
	ctx context.Context,
	sha string,
	state string,
	description string,
	targetURL string,
) error {
	trimmed := truncateStatusDescription(description)
	contextName := commitStatusContext
	status := github.RepoStatus{
		State:       &state,
		Context:     &contextName,
		Description: &trimmed,
	}
	if targetURL != "" {
		status.TargetURL = &targetURL
	}

	if _, _, err := client.api.Repositories.CreateStatus(
		ctx,
		client.owner,
		client.repo,
		sha,
		status,
	); err != nil {
		slog.ErrorContext(
			ctx,
			"create GitHub commit status",
			"commit",
			sha,
			"state",
			state,
			"err",
			err,
		)

		return fmt.Errorf("create commit status on %s: %w", sha, err)
	}

	return nil
}

func (client githubClient) commitStatusIsPending(ctx context.Context, sha string) (bool, error) {
	opts := &github.ListOptions{PerPage: githubStatusesPerPage}

	for {
		combined, resp, err := client.api.Repositories.GetCombinedStatus(
			ctx,
			client.owner,
			client.repo,
			sha,
			opts,
		)
		if err != nil {
			slog.ErrorContext(ctx, "read GitHub commit status", "commit", sha, "err", err)

			return false, fmt.Errorf("read commit status on %s: %w", sha, err)
		}

		for _, status := range combined.Statuses {
			if status.GetContext() == commitStatusContext {
				return strings.EqualFold(status.GetState(), commitStatusPending), nil
			}
		}

		if resp.NextPage == 0 {
			return false, nil
		}

		opts.Page = resp.NextPage
	}
}

type workflowDispatchPayload struct {
	Ref              string            `json:"ref"`
	Inputs           map[string]string `json:"inputs"`
	ReturnRunDetails bool              `json:"return_run_details"`
}

func (client githubClient) dispatchWorkflow(
	ctx context.Context,
	workflowFile string,
	ref string,
	baseSHA string,
	headSHA string,
) (string, error) {
	endpoint := fmt.Sprintf(
		"repos/%s/%s/actions/workflows/%s/dispatches",
		client.owner,
		client.repo,
		workflowFile,
	)
	payload := workflowDispatchPayload{
		Ref: ref,
		Inputs: map[string]string{
			"base": baseSHA,
			"head": headSHA,
		},
		ReturnRunDetails: true,
	}

	req, err := client.api.NewRequest(ctx, http.MethodPost, endpoint, payload)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"prepare workflow dispatch request",
			"workflow",
			workflowFile,
			"err",
			err,
		)

		return "", fmt.Errorf("prepare dispatch for %s: %w", workflowFile, err)
	}

	var details github.WorkflowDispatchRunDetails
	if _, err := client.api.Do(req, &details); err != nil {
		slog.ErrorContext(
			ctx,
			"dispatch GitHub Actions workflow",
			"workflow",
			workflowFile,
			"ref",
			ref,
			"err",
			err,
		)

		return "", fmt.Errorf("dispatch workflow %s on %s: %w", workflowFile, ref, err)
	}

	return strings.TrimSpace(details.GetHTMLURL()), nil
}

func (client githubClient) hasActiveWorkflowRun(
	ctx context.Context,
	workflowFile string,
	sha string,
	excludeRunID int64,
) (bool, error) {
	opts := &github.ListWorkflowRunsOptions{Event: workflowDispatchEvent}
	opts.PerPage = githubCommentsPerPage
	runs, resp, err := client.api.Actions.ListWorkflowRunsByFileName(
		ctx,
		client.owner,
		client.repo,
		workflowFile,
		opts,
	)
	if err != nil {
		if isGitHubStatus(err, resp, http.StatusNotFound) {
			return false, nil
		}

		slog.ErrorContext(
			ctx,
			"list GitHub Actions workflow runs",
			"workflow",
			workflowFile,
			"commit",
			sha,
			"err",
			err,
		)

		return false, fmt.Errorf("list workflow runs for %s: %w", workflowFile, err)
	}

	needle := strings.ToLower(sha)

	for _, run := range runs.WorkflowRuns {
		if run.GetID() == excludeRunID {
			continue
		}

		if strings.EqualFold(run.GetStatus(), workflowCompletedStatus) {
			continue
		}

		if strings.Contains(strings.ToLower(run.GetDisplayTitle()), needle) {
			return true, nil
		}
	}

	return false, nil
}

func truncateStatusDescription(description string) string {
	runes := []rune(strings.TrimSpace(description))
	if len(runes) <= commitStatusMaxDescription {
		return string(runes)
	}

	return string(runes[:commitStatusMaxDescription-3]) + "..."
}
