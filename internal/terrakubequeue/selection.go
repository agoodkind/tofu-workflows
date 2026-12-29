package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func (step commitStep) affectedTargets(
	ctx context.Context,
	repo *git.Repository,
	authorized []Target,
) ([]Target, error) {
	head, err := targetsAt(ctx, repo, step.head)
	if err != nil {
		return nil, err
	}

	// A commit can introduce the first enrollment file.
	base, err := targetsAt(ctx, repo, step.base)
	if err != nil && !errors.Is(err, object.ErrFileNotFound) {
		return nil, err
	}

	previous := make(map[string]string, len(base))
	for _, entry := range base {
		previous[entry.WorkspaceID] = entry.Root
	}

	var selected []Target

	for _, entry := range filterActiveHeadTargets(head, authorized) {
		if previous[entry.WorkspaceID] != entry.Root {
			selected = append(selected, entry)

			continue
		}

		source := gitSource{Root: entry.Root, Shared: entry.Shared}
		changed, err := source.affectedInRepository(ctx, repo, step.base, step.head)
		if err != nil {
			return nil, err
		}

		if changed {
			selected = append(selected, entry)
		}
	}

	return selected, nil
}

func targetsAt(ctx context.Context, repo *git.Repository, sha string) ([]Target, error) {
	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		slog.ErrorContext(ctx, "read enrollment commit", "commit", sha, "err", err)

		return nil, fmt.Errorf("read commit %s: %w", sha, err)
	}

	loaded, err := readHistoricalEnrollmentFromCommit(ctx, commit)
	if err != nil {
		return nil, err
	}

	return enabledDirectTargets(loaded.targets), nil
}
