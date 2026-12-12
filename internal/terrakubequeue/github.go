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
	"strings"
)

const (
	defaultGitHubAPIURL      = "https://api.github.com"
	githubAcceptHeaderValue  = "application/vnd.github+json"
	githubAPIVersionHeader   = "X-Github-Api-Version"
	githubAPIVersionValue    = "2022-11-28"
	githubUserAgentHeader    = "User-Agent"
	githubUserAgentValue     = "tofu-workflows"
	githubJSONContentType    = "application/json"
	githubCommentsPerPage    = 100
	githubMaxCommentPages    = 100
	githubClosedState        = "closed"
	githubCommitPullsPathFmt = "/repos/%s/commits/%s/pulls"
	githubIssueCommentsFmt   = "/repos/%s/issues/%d/comments"
	githubListCommentsFmt    = "/repos/%s/issues/%d/comments?per_page=%d&page=%d"
	githubUpdateCommentFmt   = "/repos/%s/issues/comments/%d"
)

var (
	errMissingGitHubToken = errors.New(
		githubAuthEnv + " is required to read or post pull request comments",
	)
	errInvalidGitHubAPIURL = errors.New(githubAPIURLEnv + " must be an HTTP or HTTPS URL")
	errGitHubAPI           = errors.New("GitHub API request failed")
)

type githubClient struct {
	baseURL    string
	repository string
	token      string
	httpClient *http.Client
}

type githubIssueComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
}

type githubCommentRequest struct {
	Body string `json:"body"`
}

type githubPullRequest struct {
	Number         int     `json:"number"`
	State          string  `json:"state"`
	MergedAt       *string `json:"merged_at"`
	MergeCommitSHA string  `json:"merge_commit_sha"`
}

func newGitHubClient(
	env func(string) string,
	repository string,
	httpClient *http.Client,
) (githubClient, error) {
	token := strings.TrimSpace(resolveSetting(env(githubAuthEnv), env(ghAuthEnv)))
	if token == "" {
		return githubClient{}, errMissingGitHubToken
	}

	baseURL := strings.TrimSpace(env(githubAPIURLEnv))
	if baseURL == "" {
		baseURL = defaultGitHubAPIURL
	}

	if !validHTTPURL(baseURL) {
		return githubClient{}, errInvalidGitHubAPIURL
	}

	return githubClient{
		baseURL:    strings.TrimRight(baseURL, httpPathSeparator),
		repository: repository,
		token:      token,
		httpClient: httpClient,
	}, nil
}

func githubRequest[T githubIssueComment | []githubIssueComment | []githubPullRequest](
	ctx context.Context,
	client githubClient,
	method string,
	endpointPath string,
	body io.Reader,
	output *T,
) error {
	req, err := http.NewRequestWithContext(ctx, method, client.baseURL+endpointPath, body)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"prepare GitHub request",
			"method",
			method,
			"path",
			endpointPath,
			"err",
			err,
		)

		return fmt.Errorf("prepare GitHub request: %w", err)
	}

	req.Header.Set(authorizationHeader, bearerPrefix+client.token)
	req.Header.Set(acceptHeader, githubAcceptHeaderValue)
	req.Header.Set(githubAPIVersionHeader, githubAPIVersionValue)
	req.Header.Set(githubUserAgentHeader, githubUserAgentValue)

	if body != nil {
		req.Header.Set(contentTypeHeader, githubJSONContentType)
	}

	res, err := client.httpClient.Do(req)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"send GitHub request",
			"method",
			method,
			"path",
			endpointPath,
			"err",
			err,
		)

		return fmt.Errorf("send GitHub request: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		slog.ErrorContext(
			ctx,
			"GitHub API returned error status",
			"method",
			method,
			"path",
			endpointPath,
			"status",
			res.Status,
			"err",
			errGitHubAPI,
		)

		return fmt.Errorf("%w: %s %s returned %s", errGitHubAPI, method, endpointPath, res.Status)
	}

	if output == nil {
		return nil
	}

	if err := json.NewDecoder(res.Body).Decode(output); err != nil {
		slog.ErrorContext(
			ctx,
			"decode GitHub response",
			"method",
			method,
			"path",
			endpointPath,
			"err",
			err,
		)

		return fmt.Errorf("decode GitHub response: %w", err)
	}

	return nil
}

func (client githubClient) findMergedPR(
	ctx context.Context,
	sha string,
) (int, bool, error) {
	var pulls []githubPullRequest

	endpointPath := fmt.Sprintf(githubCommitPullsPathFmt, client.repository, sha)
	if err := githubRequest(ctx, client, http.MethodGet, endpointPath, nil, &pulls); err != nil {
		return 0, false, err
	}

	number, ok := selectMergedPR(pulls, sha)

	return number, ok, nil
}

func selectMergedPR(pulls []githubPullRequest, sha string) (int, bool) {
	for _, pull := range pulls {
		if pull.Number > 0 && strings.EqualFold(pull.MergeCommitSHA, sha) && isMergedPR(pull) {
			return pull.Number, true
		}
	}

	for _, pull := range pulls {
		if pull.Number > 0 && strings.EqualFold(pull.MergeCommitSHA, sha) &&
			pull.State == githubClosedState {
			return pull.Number, true
		}
	}

	for _, pull := range pulls {
		if pull.Number > 0 && isMergedPR(pull) {
			return pull.Number, true
		}
	}

	for _, pull := range pulls {
		if pull.Number > 0 && pull.State == githubClosedState {
			return pull.Number, true
		}
	}

	return 0, false
}

func isMergedPR(pull githubPullRequest) bool {
	return pull.MergedAt != nil && strings.TrimSpace(*pull.MergedAt) != ""
}

func (client githubClient) findStickyComment(
	ctx context.Context,
	prNumber int,
	marker string,
) (int64, bool, error) {
	for page := 1; page <= githubMaxCommentPages; page++ {
		var comments []githubIssueComment

		endpointPath := fmt.Sprintf(
			githubListCommentsFmt,
			client.repository,
			prNumber,
			githubCommentsPerPage,
			page,
		)
		if err := githubRequest(
			ctx,
			client,
			http.MethodGet,
			endpointPath,
			nil,
			&comments,
		); err != nil {
			return 0, false, err
		}

		for _, comment := range comments {
			if strings.Contains(comment.Body, marker) {
				return comment.ID, true, nil
			}
		}

		if len(comments) < githubCommentsPerPage {
			return 0, false, nil
		}
	}

	return 0, false, nil
}

func (client githubClient) upsertStickyComment(
	ctx context.Context,
	prNumber int,
	existingID int64,
	body string,
) (int64, error) {
	encoded, err := json.Marshal(githubCommentRequest{Body: body})
	if err != nil {
		slog.ErrorContext(ctx, "encode GitHub comment request", "pr", prNumber, "err", err)

		return 0, fmt.Errorf("encode GitHub comment request: %w", err)
	}

	if existingID != 0 {
		endpointPath := fmt.Sprintf(githubUpdateCommentFmt, client.repository, existingID)
		if err := githubRequest[githubIssueComment](
			ctx,
			client,
			http.MethodPatch,
			endpointPath,
			bytes.NewReader(encoded),
			nil,
		); err != nil {
			return 0, err
		}

		return existingID, nil
	}

	var created githubIssueComment

	endpointPath := fmt.Sprintf(githubIssueCommentsFmt, client.repository, prNumber)
	if err := githubRequest(
		ctx,
		client,
		http.MethodPost,
		endpointPath,
		bytes.NewReader(encoded),
		&created,
	); err != nil {
		return 0, err
	}

	return created.ID, nil
}
