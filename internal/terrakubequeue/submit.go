package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

var (
	errCommitOutsideMain = errors.New("commit is outside main first-parent history")
	errRootCommit        = errors.New("cannot compute parent diff for a root commit")
	errSubmitRepository  = errors.New(
		promotionRepositoryEnv + " or " + githubRepositoryEnv +
			" must be a GitHub owner/repository name",
	)
)

type commitStep struct {
	base string
	head string
}

type submitConfig struct {
	baseURL        string
	organization   string
	template       string
	expectedOrigin string
}

// Submit queues native Terrakube jobs with commit IDs in Git merge order for
// enabled workspaces with changed files or imported modules between base and
// head on main.
//
// Submit skips commits that already have a matching Terrakube job. When base
// equals head, Submit compares head against its first parent. Submit reads
// Terrakube API settings from environment variables and falls back to the
// reviewed enrollment's terrakube configuration, and reads the repository from
// PROMOTION_GITHUB_REPOSITORY or GITHUB_REPOSITORY.
//
// Example: commit A edits a shared module that alpha imports, and commit B
// edits opentofu/beta/main.tf directly while TERRAKUBE_API_URL is unset and
// enrollments.json provides terrakube.api_url.
//
//	// First call queues alpha at commitA and beta at commitB; second call skips both.
//	firstErr := service.Submit(ctx, "./configs", baseSHA, commitB)
//	replayErr := service.Submit(ctx, "./configs", baseSHA, commitB)
//	fmt.Println(firstErr, replayErr) // <nil> <nil>
func (service Service) Submit(ctx context.Context, checkout, base, head string) error {
	baseSHA := canonicalCommit(base)
	headSHA := canonicalCommit(head)
	if baseSHA == "" || headSHA == "" {
		return errRevision
	}

	loaded, err := readEnrollment(ctx, checkout)
	if err != nil {
		return err
	}

	cfg, err := service.readSubmitConfig(loaded.terrakube)
	if err != nil {
		return err
	}

	targets := enabledDirectTargets(loaded.targets)
	if len(targets) == 0 {
		return nil
	}

	repo, err := gitSource{Directory: checkout}.repository()
	if err != nil {
		return err
	}

	steps, err := firstParentSteps(ctx, repo, baseSHA, headSHA)
	if err != nil {
		return err
	}

	verified := map[string]bool{}

	for _, step := range steps {
		if err := service.submitStep(
			ctx,
			repo,
			checkout,
			cfg,
			targets,
			verified,
			step,
		); err != nil {
			return err
		}
	}

	return nil
}

func (service Service) readSubmitConfig(fallback *TerrakubeConfig) (submitConfig, error) {
	env := service.deps.Environment
	repository := resolveSetting(env(promotionRepositoryEnv), env(githubRepositoryEnv))
	if !repoName.MatchString(repository) || !validRepoPath(repository) {
		return submitConfig{}, errSubmitRepository
	}

	var fallbackAPIURL, fallbackOrgID, fallbackTemplateID string
	if fallback != nil {
		fallbackAPIURL = fallback.APIURL
		fallbackOrgID = fallback.OrganizationID
		fallbackTemplateID = fallback.TemplateID
	}

	cfg := submitConfig{
		baseURL:        resolveSetting(env(apiURLEnv), fallbackAPIURL),
		organization:   resolveSetting(env(organizationIDEnv), fallbackOrgID),
		template:       resolveSetting(env(templateIDEnv), fallbackTemplateID),
		expectedOrigin: githubHTTPSOrigin + repository,
	}

	probe := apiClient{
		BaseURL:      cfg.baseURL,
		Organization: cfg.organization,
		Workspace:    cfg.organization,
		Template:     cfg.template,
		Token:        service.deps.Token,
		Client:       service.deps.HTTPClient,
	}
	if err := probe.validate(); err != nil {
		return submitConfig{}, err
	}

	return cfg, nil
}

func resolveSetting(primary, fallback string) string {
	if primary != "" {
		return primary
	}

	return fallback
}

func enabledDirectTargets(entries []Target) []Target {
	var result []Target

	for _, entry := range entries {
		if entry.Enabled != nil && *entry.Enabled && entry.WorkspaceID != "" {
			result = append(result, entry)
		}
	}

	return result
}

func (service Service) submitStep(
	ctx context.Context,
	repo *git.Repository,
	checkout string,
	cfg submitConfig,
	targets []Target,
	verified map[string]bool,
	step commitStep,
) error {
	for _, entry := range targets {
		source := gitSource{Directory: checkout, Root: entry.Root, Shared: entry.Shared}
		affected, err := source.affectedInRepository(ctx, repo, step.base, step.head)
		if err != nil {
			return err
		}

		if !affected {
			continue
		}

		if err := service.submitWorkspaceCommit(ctx, cfg, entry, verified, step.head); err != nil {
			return err
		}
	}

	return nil
}

func (service Service) submitWorkspaceCommit(
	ctx context.Context,
	cfg submitConfig,
	entry Target,
	verified map[string]bool,
	sha string,
) error {
	api := apiClient{
		BaseURL:      cfg.baseURL,
		Organization: cfg.organization,
		Workspace:    entry.WorkspaceID,
		Template:     cfg.template,
		Token:        service.deps.Token,
		Client:       service.deps.HTTPClient,
	}
	if err := api.validate(); err != nil {
		return err
	}

	if !verified[entry.WorkspaceID] {
		if err := api.verifyDirectWorkspace(ctx, cfg.expectedOrigin); err != nil {
			slog.ErrorContext(
				ctx,
				"verify direct Terrakube workspace",
				"workspace",
				entry.Name,
				"err",
				err,
			)

			return fmt.Errorf("verify workspace %s: %w", entry.Name, err)
		}

		verified[entry.WorkspaceID] = true
	}

	existing, err := api.Lookup(ctx, sha)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"lookup Terrakube job",
			"workspace",
			entry.Name,
			"commit",
			sha,
			"err",
			err,
		)

		return fmt.Errorf("lookup job for %s at %s: %w", entry.Name, sha, err)
	}

	if len(existing) > 0 {
		slog.InfoContext(
			ctx,
			"Terrakube job already submitted",
			"workspace",
			entry.Name,
			"commit",
			sha,
			"job",
			existing[0].ID,
		)

		return nil
	}

	jobID, err := api.SubmitCommit(ctx, sha)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"submit Terrakube job",
			"workspace",
			entry.Name,
			"commit",
			sha,
			"err",
			err,
		)

		return fmt.Errorf("submit job for %s at %s: %w", entry.Name, sha, err)
	}

	slog.InfoContext(
		ctx,
		"submitted Terrakube job",
		"workspace",
		entry.Name,
		"commit",
		sha,
		"job",
		jobID,
	)

	return nil
}

func firstParentSteps(
	ctx context.Context,
	repo *git.Repository,
	base string,
	head string,
) ([]commitStep, error) {
	mainTip, err := commitAtRef(repo, originMain)
	if err != nil {
		return nil, err
	}

	headCommit, err := findOnFirstParent(ctx, mainTip, head)
	if err != nil {
		return nil, err
	}

	if base == head {
		return singleCommitStep(ctx, headCommit, head)
	}

	return walkCommitRange(ctx, headCommit, base)
}

func findOnFirstParent(
	ctx context.Context,
	tip *object.Commit,
	target string,
) (*object.Commit, error) {
	cursor := tip
	for cursor.Hash.String() != target {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(ctx, "verify commit on main cancelled", "commit", target, "err", err)

			return nil, fmt.Errorf("verify commit on main: %w", err)
		}

		if cursor.NumParents() == 0 {
			slog.ErrorContext(
				ctx,
				"commit outside main first-parent history",
				"commit",
				target,
				"err",
				errCommitOutsideMain,
			)

			return nil, fmt.Errorf("%w: %s", errCommitOutsideMain, target)
		}

		parent, err := cursor.Parent(0)
		if err != nil {
			slog.ErrorContext(ctx, "read first parent commit", "commit", cursor.Hash, "err", err)

			return nil, fmt.Errorf("read first parent of %s: %w", cursor.Hash, err)
		}

		cursor = parent
	}

	return cursor, nil
}

func singleCommitStep(
	ctx context.Context,
	headCommit *object.Commit,
	head string,
) ([]commitStep, error) {
	if headCommit.NumParents() == 0 {
		slog.ErrorContext(
			ctx,
			"root commit lacks a parent diff",
			"commit",
			head,
			"err",
			errRootCommit,
		)

		return nil, fmt.Errorf("%w: %s", errRootCommit, head)
	}

	parent, err := headCommit.Parent(0)
	if err != nil {
		slog.ErrorContext(ctx, "read first parent commit", "commit", head, "err", err)

		return nil, fmt.Errorf("read first parent of %s: %w", head, err)
	}

	return []commitStep{{base: parent.Hash.String(), head: head}}, nil
}

func walkCommitRange(
	ctx context.Context,
	headCommit *object.Commit,
	base string,
) ([]commitStep, error) {
	var steps []commitStep

	cursor := headCommit

	for cursor.Hash.String() != base {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(ctx, "walk commit range cancelled", "base", base, "err", err)

			return nil, fmt.Errorf("walk commit range: %w", err)
		}

		if cursor.NumParents() == 0 {
			slog.ErrorContext(
				ctx,
				"base commit outside first-parent history",
				"base",
				base,
				"head",
				headCommit.Hash,
				"err",
				reconcile.ErrQueue,
			)

			return nil, fmt.Errorf(
				"%w: base %s is outside %s first-parent history",
				reconcile.ErrQueue,
				base,
				headCommit.Hash.String(),
			)
		}

		parent, err := cursor.Parent(0)
		if err != nil {
			slog.ErrorContext(ctx, "read first parent commit", "commit", cursor.Hash, "err", err)

			return nil, fmt.Errorf("read first parent of %s: %w", cursor.Hash, err)
		}

		steps = append(steps, commitStep{base: parent.Hash.String(), head: cursor.Hash.String()})
		cursor = parent
	}

	slices.Reverse(steps)

	return steps, nil
}
