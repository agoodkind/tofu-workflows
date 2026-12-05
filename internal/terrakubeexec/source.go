// Checkout validation restricts deployment to unchanged Configs main content.

package terrakubeexec

import (
	"errors"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	mainBranch              = "main"
	mainRef                 = "refs/remotes/origin/main"
	gitOriginName           = "origin"
	executorCommitFile      = "commitHash.info"
	executorScriptFile      = "userScript.sh"
	executorDirectoryPrefix = ".terrakube/"
)

type trackedFileReader func(string) (string, error)

func openCheckout(root, origin string) (*git.Repository, *object.Commit, error) {
	repo, err := git.PlainOpen(root)
	if err != nil {
		return nil, nil, executionError("open Terrakube checkout", err)
	}

	commit, err := verifyCheckout(repo, origin)

	return repo, commit, err
}

func verifyCheckout(repo *git.Repository, origin string) (*object.Commit, error) {
	remote, err := repo.Remote(gitOriginName)
	if err != nil {
		return nil, executionError("read Configs Git origin", err)
	}

	urls := remote.Config().URLs
	if len(urls) != 1 || urls[0] != origin {
		return nil, errDifferentOrigin
	}

	head, err := repo.Head()
	if err != nil {
		return nil, executionError("read Configs HEAD", err)
	}

	if head.Name().IsBranch() && head.Name() != plumbing.NewBranchReferenceName(mainBranch) {
		return nil, errCheckoutBranch
	}

	main, err := repo.Reference(mainRef, false)
	if err != nil {
		return nil, executionError("read local Configs origin/main", err)
	}

	if head.Hash() != main.Hash() {
		return nil, errCheckoutMain
	}

	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, executionError("read Configs checkout commit", err)
	}

	return commit, requireCleanCheckout(repo)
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

func verifyPlannedCheckout(repo *git.Repository, origin string, planned plumbing.Hash) error {
	current, err := verifyCheckout(repo, origin)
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
	errCheckoutBranch  = errors.New("checkout uses a branch other than main")
	errCheckoutMain    = errors.New("checkout does not match local Configs origin/main")
	errDirtyCheckout   = errors.New("checkout has uncommitted changes")
)
