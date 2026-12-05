// Checkout validation restricts deployment to a reviewed promotion commit.

package terrakubeexec

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

const (
	mainBranch              = "main"
	promotionBranchPrefix   = "terrakube/"
	gitOriginName           = "origin"
	forcedRefSpecPrefix     = "+"
	refSpecSeparator        = ":"
	unshallowDepth          = math.MaxInt32 // Git protocol infinity for a shallow checkout.
	executorCommitFile      = "commitHash.info"
	executorScriptFile      = "userScript.sh"
	executorDirectoryPrefix = ".terrakube/"
)

type trackedFileReader func(string) (string, error)

type checkoutTarget struct {
	origin string
	branch string
	auth   transport.AuthMethod
}

func (target checkoutTarget) open(
	ctx context.Context,
	root string,
) (*git.Repository, *object.Commit, error) {
	repo, err := git.PlainOpen(root)
	if err != nil {
		return nil, nil, executionError("open Terrakube checkout", err)
	}

	commit, err := target.verify(ctx, repo)

	return repo, commit, err
}

func (target checkoutTarget) verify(
	ctx context.Context,
	repo *git.Repository,
) (*object.Commit, error) {
	remote, err := repo.Remote(gitOriginName)
	if err != nil {
		return nil, executionError("read Configs Git origin", err)
	}

	urls := remote.Config().URLs
	if len(urls) != 1 || urls[0] != target.origin {
		return nil, errDifferentOrigin
	}

	if err := target.fetchReviewedRefs(ctx, repo, remote); err != nil {
		return nil, err
	}

	head, err := repo.Head()
	if err != nil {
		return nil, executionError("read Configs HEAD", err)
	}

	if head.Name().IsBranch() && head.Name() != plumbing.NewBranchReferenceName(target.branch) {
		return nil, errCheckoutBranch
	}

	promotion, err := repo.Reference(
		plumbing.NewRemoteReferenceName(gitOriginName, target.branch),
		false,
	)
	if err != nil {
		return nil, executionError("read Configs promotion branch", err)
	}

	if head.Hash() != promotion.Hash() {
		return nil, errCheckoutPromotion
	}

	commit, err := verifiedMainCommit(ctx, repo, head.Hash())
	if err != nil {
		return nil, err
	}

	return commit, requireCleanCheckout(repo)
}

func (target checkoutTarget) fetchReviewedRefs(
	ctx context.Context,
	repo *git.Repository,
	remote *git.Remote,
) error {
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return executionError("check Configs checkout history", err)
	}

	refSpec := func(branch string) config.RefSpec {
		source := plumbing.NewBranchReferenceName(branch)
		destination := plumbing.NewRemoteReferenceName(gitOriginName, branch)

		return config.RefSpec(
			forcedRefSpecPrefix + source.String() + refSpecSeparator + destination.String(),
		)
	}

	options := &git.FetchOptions{
		RemoteURL: target.origin,
		Auth:      target.auth,
		RefSpecs:  []config.RefSpec{refSpec(mainBranch), refSpec(target.branch)},
		Tags:      git.NoTags,
	}
	if len(shallow) > 0 {
		options.Depth = unshallowDepth
	}

	if err := remote.FetchContext(ctx, options); err != nil &&
		!errors.Is(err, git.NoErrAlreadyUpToDate) {
		return executionError("fetch trusted Configs main and promotion refs", err)
	}

	return nil
}

func verifiedMainCommit(
	ctx context.Context,
	repo *git.Repository,
	checkout plumbing.Hash,
) (*object.Commit, error) {
	main, err := repo.Reference(plumbing.NewRemoteReferenceName(gitOriginName, mainBranch), false)
	if err != nil {
		return nil, executionError("read trusted Configs main", err)
	}

	for hash := main.Hash(); ; {
		if err := ctx.Err(); err != nil {
			return nil, executionError("check reviewed Configs commit", err)
		}

		commit, err := repo.CommitObject(hash)
		if err != nil {
			return nil, executionError("read Configs main first-parent history", err)
		}

		if commit.Hash == checkout {
			return commit, nil
		}

		if commit.NumParents() == 0 {
			return nil, errCheckoutMain
		}

		hash = commit.ParentHashes[0]
	}
}

func requireCleanCheckout(repo *git.Repository) error {
	worktree, err := repo.Worktree()
	if err != nil {
		return executionError("open Configs worktree", err)
	}

	status, err := worktree.Status()
	if err != nil {
		return executionError("check Configs worktree status", err)
	}

	for path, state := range status {
		if state.Staging == git.Untracked && state.Worktree == git.Untracked &&
			(path == executorCommitFile || path == executorScriptFile ||
				strings.HasPrefix(path, executorDirectoryPrefix)) {
			continue
		}

		if state.Staging != git.Unmodified || state.Worktree != git.Unmodified {
			return errDirtyCheckout
		}
	}

	return nil
}

func (target checkoutTarget) verifyPlannedCheckout(
	ctx context.Context,
	repo *git.Repository,
	planned plumbing.Hash,
) error {
	current, err := target.verify(ctx, repo)
	if err != nil {
		return err
	}

	if current.Hash != planned {
		return errCheckoutChanged
	}

	return nil
}

func readTrackedFile(tree *object.Tree, path string) (string, error) {
	file, err := tree.File(path)
	if err != nil {
		return "", executionError("open tracked Configs file "+path, err)
	}

	contents, err := file.Contents()
	if err != nil {
		return "", executionError("read tracked Configs file "+path, err)
	}

	return contents, nil
}

var (
	errDifferentOrigin = errors.New("configured Git origin differs from trusted Configs source")
	errCheckoutBranch  = errors.New(
		"checkout uses a different branch from the enrolled promotion branch",
	)
	errCheckoutPromotion = errors.New("checkout does not match the trusted promotion branch tip")
	errCheckoutMain      = errors.New(
		"promotion commit is outside Configs main first-parent history",
	)
	errDirtyCheckout = errors.New("checkout has uncommitted changes")
)
