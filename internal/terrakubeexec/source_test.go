package terrakubeexec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	testCheckoutFile           = "tracked.txt"
	testCheckoutInitialContent = "initial"
	testCheckoutUpdatedContent = "updated"
	testCheckoutCommitMessage  = "Update tracked file"
	testCheckoutAuthor         = "Test author"
	testCheckoutEmail          = "author@example.com"
)

func TestCheckoutUsesCloneTimeMainAndRejectsLocalChanges(t *testing.T) {
	remotePath := t.TempDir()
	remote, err := git.PlainInitWithOptions(
		remotePath,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{
				DefaultBranch: plumbing.NewBranchReferenceName(mainBranch),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	initial := commitCheckoutFile(t, remote, remotePath, testCheckoutInitialContent)
	checkoutPath := t.TempDir()
	repo, err := git.PlainClone(
		checkoutPath,
		false,
		&git.CloneOptions{
			URL:           remotePath,
			ReferenceName: plumbing.NewBranchReferenceName(mainBranch),
			SingleBranch:  true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	updated := commitCheckoutFile(t, remote, remotePath, testCheckoutUpdatedContent)
	if updated == initial {
		t.Fatal("remote main did not advance")
	}

	writeCheckoutFile(t, checkoutPath, executorCommitFile, testCheckoutInitialContent)
	commit, err := verifyCheckout(repo, remotePath)
	if err != nil {
		t.Fatal(err)
	}

	if commit.Hash != initial {
		t.Fatalf("verified commit = %s, want clone-time main %s", commit.Hash, initial)
	}

	if err := verifyPlannedCheckout(repo, remotePath, initial); err != nil {
		t.Fatalf("verify saved plan after remote main advanced: %v", err)
	}

	t.Run(
		"tracked worktree edits block saved plan",
		func(t *testing.T) {
			writeCheckoutFile(t, checkoutPath, testCheckoutFile, testCheckoutUpdatedContent)
			err := verifyPlannedCheckout(repo, remotePath, initial)
			if !errors.Is(err, errDirtyCheckout) {
				t.Fatalf("verify edited checkout: %v", err)
			}

			writeCheckoutFile(t, checkoutPath, testCheckoutFile, testCheckoutInitialContent)
		},
	)

	t.Run(
		"local HEAD mismatch blocks deployment",
		func(t *testing.T) {
			commitCheckoutFile(t, repo, checkoutPath, testCheckoutUpdatedContent)
			if _, err := verifyCheckout(repo, remotePath); !errors.Is(err, errCheckoutMain) {
				t.Fatalf("verify local HEAD outside clone-time main: %v", err)
			}
		},
	)
}

func writeCheckoutFile(t *testing.T, directory, path, contents string) {
	t.Helper()

	filename := filepath.Join(directory, path)
	if err := os.WriteFile(filename, []byte(contents), privateMode); err != nil {
		t.Fatal(err)
	}
}

func commitCheckoutFile(
	t *testing.T,
	repo *git.Repository,
	directory string,
	contents string,
) plumbing.Hash {
	t.Helper()

	writeCheckoutFile(t, directory, testCheckoutFile, contents)
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := worktree.Add(testCheckoutFile); err != nil {
		t.Fatal(err)
	}

	hash, err := worktree.Commit(
		testCheckoutCommitMessage,
		&git.CommitOptions{
			Author: &object.Signature{Name: testCheckoutAuthor, Email: testCheckoutEmail},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	return hash
}
