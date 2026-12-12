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
	githubUserAgentValue  = "tofu-workflows"
	githubCommentsPerPage = 100
	githubMaxCommentPages = 100
	githubClosedState     = "closed"
)

var (
	errMissingGitHubToken = errors.New(
		githubAuthEnv + " is required to read or post pull request comments",
	)
	errInvalidGitHubAPIURL = errors.New(githubAPIURLEnv + " must be an HTTP or HTTPS URL")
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
	owner, repo, hasSlash := strings.Cut(repository, repoPathSeparator)
	if !hasSlash || owner == "" || repo == "" {
		return githubClient{}, errSubmitRepository
	}

	token := strings.TrimSpace(resolveSetting(env(githubAuthEnv), env(ghAuthEnv)))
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

			return 0, false, fmt.Errorf("list GitHub issue comments on PR #%d: %w", prNumber, err)
		}

		for _, comment := range comments {
			if strings.Contains(comment.GetBody(), marker) {
				return comment.GetID(), true, nil
			}
		}

		if resp == nil || resp.NextPage == 0 {
			return 0, false, nil
		}

		page = resp.NextPage
	}

	return 0, false, nil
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
