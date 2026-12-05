package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const (
	publicationEnv       = "DEPLOYMENT_PUBLICATION"
	publicationSourceEnv = "DEPLOYMENT_SOURCE_REPOSITORY"
	publicationPattern   = "^[1-9][0-9]{0,19}-[1-9][0-9]{0,9}$"
	publicationJobPrefix = "deployment-image-"
	publicationDelimiter = "-"
	jobSortParameter     = "sort"
	jobLatestFirst       = "-id"
	jobPageSizeParameter = "page[size]"
	jobPageSize          = "2"
	jobFilterWildcard    = "*"
)

var (
	publicationID  = regexp.MustCompile(publicationPattern)
	errPublication = errors.New(
		"supply an enrolled source repository and a GitHub run ID and attempt for an image publication",
	)
)

func (service Service) publication() (string, string, error) {
	publication := service.deps.Environment(publicationEnv)
	repository := service.deps.Environment(publicationSourceEnv)
	if publication == "" && repository == "" {
		return "", "", nil
	}

	if !publicationID.MatchString(publication) || !repoName.MatchString(repository) ||
		!validRepoPath(repository) {
		return "", "", errPublication
	}

	return publication, repository, nil
}

func (client apiClient) SubmitPublication(
	ctx context.Context,
	revision string,
	publication string,
) (string, error) {
	if !isCanonicalCommit(revision) || !publicationID.MatchString(publication) {
		return "", errPublication
	}

	job := client.job(revision)
	job.Attributes.Comments = publicationJobPrefix + publication + publicationDelimiter + revision

	return client.submit(ctx, job)
}

func (client apiClient) LatestPublication(ctx context.Context) (*reconcile.PublicationJob, error) {
	jobs, err := client.publications(ctx, publicationJobPrefix)
	if err != nil || len(jobs) == 0 {
		return nil, err
	}

	return &jobs[0], nil
}

func (client apiClient) HasPublication(ctx context.Context, publication string) (bool, error) {
	if !publicationID.MatchString(publication) {
		return false, errPublication
	}

	jobs, err := client.publications(ctx, publicationJobPrefix+publication+publicationDelimiter)
	if len(jobs) > 1 {
		slog.ErrorContext(
			ctx,
			"multiple Terrakube jobs match one publication",
			"publication",
			publication,
			"err",
			reconcile.ErrQueue,
		)

		return false, fmt.Errorf(
			"%w: publication %s has multiple Terrakube jobs",
			reconcile.ErrQueue,
			publication,
		)
	}

	return len(jobs) == 1, err
}

func (client apiClient) publications(
	ctx context.Context,
	prefix string,
) ([]reconcile.PublicationJob, error) {
	query := url.Values{}
	query.Set(
		jobFilterParameter,
		fmt.Sprintf(jobFilterFormat, client.Workspace, prefix+jobFilterWildcard, client.Template),
	)
	query.Set(jobSortParameter, jobLatestFirst)
	query.Set(jobPageSizeParameter, jobPageSize)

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

	jobs := make([]reconcile.PublicationJob, 0, len(response.Data))
	for _, record := range response.Data {
		comment := record.Attributes.Comments
		end := strings.LastIndex(comment, publicationDelimiter)

		scoped := record.Attributes.Template == client.Template &&
			record.Relationships.Workspace.Data.ID == client.Workspace
		if record.Type != jobType || record.ID == "" || !scoped ||
			!strings.HasPrefix(comment, prefix) {
			return nil, errUnexpectedJob
		}

		if end < len(publicationJobPrefix) ||
			!publicationID.MatchString(comment[len(publicationJobPrefix):end]) ||
			!isCanonicalCommit(comment[end+1:]) {
			return nil, errUnexpectedJob
		}

		jobs = append(
			jobs,
			reconcile.PublicationJob{
				Result: reconcile.Job{
					ID:     record.ID,
					Status: record.Attributes.Status,
					Commit: record.Attributes.Commit,
				},
				Revision: comment[end+1:],
			},
		)
	}

	return jobs, nil
}
