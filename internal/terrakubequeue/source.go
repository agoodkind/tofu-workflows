package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/input"
	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

const (
	promotionTokenEnv   = "PROMOTION_GITHUB_TOKEN"
	githubAppUser       = "x-access-token"
	refSpecSeparator    = ":"
	originMain          = "refs/remotes/origin/main"
	githubHTTPSOrigin   = "https://github.com/"
	gitRepositorySuffix = ".git"
)

// gitSource finds reviewed changes for one workspace. It reads the main branch
// for merge order and the promotion branch for the last claimed commit.
type gitSource struct {
	Directory        string
	Branch           string
	Root             string
	Shared           []string
	expectedOrigin   string
	promotionToken   func() string
	allowLocalRemote bool
}

func commitAtRef(repo *git.Repository, name plumbing.ReferenceName) (*object.Commit, error) {
	ref, err := repo.Reference(name, true)
	if err != nil {
		slog.Error("resolve Git ref", "ref", name, "err", err)

		return nil, fmt.Errorf("resolve Git ref %s: %w", name, err)
	}

	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return nil, fmt.Errorf("read commit for %s: %w", name, err)
	}

	return commit, nil
}

func (g gitSource) Promotion(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		slog.WarnContext(ctx, "read promotion cancelled", "err", err)

		return "", fmt.Errorf("read promotion: %w", err)
	}

	repo, err := g.repository()
	if err != nil {
		return "", err
	}

	commit, err := commitAtRef(
		repo,
		plumbing.NewRemoteReferenceName(git.DefaultRemoteName, g.Branch),
	)
	if err != nil {
		return "", err
	}

	return commit.Hash.String(), nil
}

func (g gitSource) NextCommit(ctx context.Context, current string) (string, error) {
	if !isCanonicalCommit(current) {
		return "", errCursor
	}

	repo, err := g.repository()
	if err != nil {
		return "", err
	}

	tip, err := commitAtRef(repo, originMain)
	if err != nil {
		return "", err
	}

	var commits []string

	for tip.Hash.String() != current {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("read main history: %w", err)
		}

		if tip.NumParents() == 0 {
			slog.ErrorContext(
				ctx,
				"promotion commit is outside main",
				"commit",
				current,
				"err",
				reconcile.ErrQueue,
			)

			return "", fmt.Errorf(
				"%w: promotion %s is outside main's first-parent history",
				reconcile.ErrQueue,
				current,
			)
		}

		commits = append(commits, tip.Hash.String())
		parent, err := tip.Parent(0)
		if err != nil {
			return "", fmt.Errorf("read first parent of %s: %w", tip.Hash, err)
		}

		tip = parent
	}

	slices.Reverse(commits)

	for _, commit := range commits {
		affected, err := g.affectedInRepository(ctx, repo, current, commit)
		current = commit
		if err != nil {
			return "", err
		}

		if affected {
			return commit, nil
		}
	}

	return "", nil
}

func (g gitSource) Promote(ctx context.Context, current, next string) error {
	if !isCanonicalCommit(current) || !isCanonicalCommit(next) {
		return errRevision
	}

	repo, err := g.openCheckout(false)
	if err != nil {
		return err
	}

	remote, err := repo.Remote(git.DefaultRemoteName)
	if err != nil {
		return fmt.Errorf("read origin in %s: %w", g.Directory, err)
	}

	urls := remote.Config().URLs
	if len(urls) != 1 {
		return fmt.Errorf("%w: expected a single Git origin", reconcile.ErrQueue)
	}

	ref := plumbing.NewBranchReferenceName(g.Branch)
	if err := ref.Validate(); err != nil {
		return fmt.Errorf("validate promotion ref %s: %w", ref, err)
	}

	options := &git.PushOptions{
		RemoteName: git.DefaultRemoteName,
		RemoteURL:  urls[0],
		RefSpecs:   []config.RefSpec{config.RefSpec(next + refSpecSeparator + ref.String())},
		RequireRemoteRefs: []config.RefSpec{
			config.RefSpec(current + refSpecSeparator + ref.String()),
		},
	}
	if !g.allowLocalRemote || !filepath.IsAbs(urls[0]) {
		if !matchesPromotionRepository(urls[0], g.expectedOrigin) {
			return errPromotionOrigin
		}

		token := g.promotionToken()
		if token == "" {
			return fmt.Errorf("%w: %s is required", reconcile.ErrQueue, promotionTokenEnv)
		}

		options.Auth = &githttp.BasicAuth{Username: githubAppUser, Password: token}
	}

	// Only one worker can claim a commit. go-git checks the expected commit
	// before pushing. Git checks it again while holding the branch lock.
	// If another worker has already advanced the branch, this push fails.
	if err := remote.PushContext(ctx, options); err != nil {
		slog.ErrorContext(ctx, "claim promotion ref", "ref", ref, "err", err)

		return fmt.Errorf("claim promotion %s: %w", ref, err)
	}

	return nil
}

func (g gitSource) repository() (*git.Repository, error) {
	return g.openCheckout(true)
}

func (g gitSource) openCheckout(sharedObjectsOnly bool) (*git.Repository, error) {
	repo, err := git.PlainOpenWithOptions(
		g.Directory,
		&git.PlainOpenOptions{EnableDotGitCommonDir: true},
	)
	if sharedObjectsOnly &&
		(errors.Is(
			err,
			git.ErrUnsupportedExtensionRepositoryFormatVersion,
		) || errors.Is(err, git.ErrUnknownExtension)) {
		return openSharedObjects(g.Directory)
	}

	if err != nil {
		slog.Error("open Git checkout", "directory", g.Directory, "err", err)

		return nil, fmt.Errorf("open Git checkout %s: %w", g.Directory, err)
	}

	return repo, nil
}

func affects(files, inputs []string) bool {
	for _, file := range files {
		if file == "" {
			continue
		}

		for _, input := range inputs {
			if matchesInput(file, input) {
				return true
			}
		}
	}

	return false
}

func affectsDirectories(files, directories []string) bool {
	for _, file := range files {
		if file == "" || !isOpenTofuConfigFile(file) {
			continue
		}

		fileDir := path.Dir(file)

		for _, dir := range directories {
			if dir == repoRootPath || fileDir == dir {
				return true
			}
		}
	}

	return false
}

func matchesInput(file, input string) bool {
	if isGlobInput(input) {
		return matchGlob(input, file)
	}

	return input == repoRootPath || file == input ||
		strings.HasPrefix(file, input+repoPathSeparator)
}

var (
	errCursor          = errors.New("missing full cursor SHA")
	errRevision        = errors.New("promotion requires full commit IDs")
	errPromotionOrigin = fmt.Errorf(
		"%w: Git origin does not match the GitHub repository selected by the deployment job",
		reconcile.ErrQueue,
	)
)

func (source gitSource) affected(ctx context.Context, base, head string) (bool, error) {
	base = canonicalCommit(base)
	head = canonicalCommit(head)
	if base == "" || head == "" {
		return false, errRevision
	}

	repo, err := source.repository()
	if err != nil {
		return false, err
	}

	return source.affectedInRepository(ctx, repo, base, head)
}

func (source gitSource) affectedInRepository(
	ctx context.Context,
	repo *git.Repository,
	base string,
	head string,
) (bool, error) {
	before, err := commitTree(repo, base)
	if err != nil {
		return false, err
	}

	after, err := commitTree(repo, head)
	if err != nil {
		return false, err
	}

	changes, err := object.DiffTreeContext(ctx, before, after)
	if err != nil {
		slog.ErrorContext(ctx, "compare commit trees", "base", base, "head", head, "err", err)

		return false, fmt.Errorf("compare commits %s and %s: %w", base, head, err)
	}

	var changed []string

	for _, change := range changes {
		changed = append(changed, change.From.Name, change.To.Name)
	}

	if affects(changed, source.Shared) || affectsDirectories(changed, []string{source.Root}) {
		return true, nil
	}

	if len(changes) == 0 {
		return false, nil
	}

	for _, tree := range []*object.Tree{before, after} {
		modules, err := source.modulePaths(ctx, tree)
		if err != nil {
			return false, err
		}

		if affectsDirectories(changed, modules.directories) ||
			affects(changed, modules.inputs) {
			return true, nil
		}
	}

	return false, nil
}

func commitTree(repo *git.Repository, sha string) (*object.Tree, error) {
	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		slog.Error("read Git commit", "commit", sha, "err", err)

		return nil, fmt.Errorf("read commit %s: %w", sha, err)
	}

	tree, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("read tree at %s: %w", sha, err)
	}

	return tree, nil
}

func trackedContents(tree *object.Tree, path string) (string, error) {
	file, err := tree.File(path)
	if err != nil {
		slog.Error("open tracked file", "path", path, "tree", tree.Hash, "err", err)

		return "", fmt.Errorf("open %s in tree %s: %w", path, tree.Hash, err)
	}

	data, err := file.Contents()
	if err != nil {
		return "", fmt.Errorf("read %s in tree %s: %w", path, tree.Hash, err)
	}

	return data, nil
}

func isCanonicalCommit(value string) bool {
	return input.Commit(value) && value == strings.ToLower(value)
}

func canonicalCommit(value string) string {
	if !input.Commit(value) {
		return ""
	}

	return strings.ToLower(value)
}
