package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/go-github/v93/github"
)

const actionsBot = "github-actions[bot]"

var errMissingComment = errors.New(
	"cannot fit the workspace heading and code fences in a GitHub comment",
)

type commentPart struct {
	id   int64
	body string
}

type commentSeries struct {
	parts        map[int]commentPart
	deferCleanup bool
}

func (series *commentSeries) publish(
	ctx context.Context,
	client githubClient,
	prNumber int,
	primaryID int64,
	marker string,
	pages []string,
	checkOwner func(context.Context) error,
) (int64, error) {
	if len(pages) == 0 {
		return 0, errMissingComment
	}

	prefix := strings.TrimSuffix(marker, markerEnd) + "-part:"
	if series.parts == nil {
		if err := series.load(ctx, client, prNumber, primaryID, prefix); err != nil {
			return 0, err
		}
	}

	// Progress can omit a workspace until its plan finishes. Keep its comments for reuse.
	if !series.deferCleanup {
		if err := series.prune(ctx, client, len(pages), checkOwner); err != nil {
			return 0, err
		}
	}

	// Publish each destination before linking to it. The final edit clears the run marker.
	for index := len(pages) - 1; index >= 0; index-- {
		body, err := series.linkedBody(pages, index, prefix)
		if err != nil {
			return 0, err
		}

		part := series.parts[index]
		if part.body == body {
			continue
		}

		if checkOwner != nil {
			if err := checkOwner(ctx); err != nil {
				return 0, err
			}
		}

		saved, err := client.upsertStickyComment(ctx, prNumber, part.id, body)
		if err != nil {
			return 0, err
		}

		series.parts[index] = commentPart{id: saved, body: body}
	}

	return series.parts[0].id, nil
}

func (series *commentSeries) linkedBody(pages []string, index int, prefix string) (string, error) {
	partNumber := index + 1
	body := pages[index]
	if index > 0 {
		body = prefix + strconv.Itoa(partNumber) + markerEnd + "\n" + body
	}

	if index+1 < len(pages) {
		link, err := renderTemplate(
			"continue",
			continuationLink{partNumber + 1, series.parts[index+1].id},
		)
		if err != nil {
			return "", err
		}

		body += link
	}

	return body, nil
}

func (series *commentSeries) load(
	ctx context.Context,
	client githubClient,
	prNumber int,
	id int64,
	prefix string,
) error {
	parts := map[int]commentPart{0: {id: id}}

	err := client.visitComments(
		ctx,
		prNumber,
		func(comment *github.IssueComment) bool {
			if comment.GetUser().GetLogin() != actionsBot {
				return true
			}

			line, _, _ := strings.Cut(comment.GetBody(), "\n")
			number, matches := strings.CutPrefix(line, prefix)
			if !matches {
				return true
			}

			number, matches = strings.CutSuffix(number, markerEnd)
			page, err := strconv.Atoi(number)
			if matches && err == nil && page > 1 {
				parts[page-1] = commentPart{id: comment.GetID(), body: comment.GetBody()}
			}

			return true
		},
	)
	if err != nil {
		return err
	}

	series.parts = parts

	return nil
}

func (series *commentSeries) prune(
	ctx context.Context,
	client githubClient,
	count int,
	checkOwner func(context.Context) error,
) error {
	for index, part := range series.parts {
		if index < count {
			continue
		}

		if checkOwner != nil {
			if err := checkOwner(ctx); err != nil {
				return err
			}
		}

		_, err := client.api.Issues.DeleteComment(ctx, client.owner, client.repo, part.id)
		if err != nil {
			slog.ErrorContext(
				ctx,
				"delete obsolete Terrakube comment",
				"comment",
				part.id,
				"err",
				err,
			)

			return fmt.Errorf("delete obsolete Terrakube comment %d: %w", part.id, err)
		}

		delete(series.parts, index)
	}

	return nil
}
