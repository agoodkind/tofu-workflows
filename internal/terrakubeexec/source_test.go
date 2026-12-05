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
	testCheckoutFile            = "tracked.txt"
	testCheckoutInitialContent  = "initial"
	testCheckoutUpdatedContent  = "updated"
	testCheckoutDivergedContent = "diverged"
	testCheckoutCommitMessage   = "Update tracked file"
	testCheckoutAuthor          = "Test author"
	testCheckoutEmail           = "author@example.com"
	testCheckoutPromotionBranch = "terrakube/shop-qa"
)

func TestCheckoutUsesPromotionCommitEvenAfterMainAdvances(t *testing.T) {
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
	promotion := plumbing.NewBranchReferenceName(testCheckoutPromotionBranch)
	setCheckoutReference(t, remote, promotion, initial)
	updated := commitCheckoutFile(t, remote, remotePath, testCheckoutUpdatedContent)
	if updated == initial {
		t.Fatal("remote main did not advance")
	}

	checkoutPath := t.TempDir()
	repo, err := git.PlainClone(
		checkoutPath,
		false,
		&git.CloneOptions{
			URL:           remotePath,
			ReferenceName: promotion,
			SingleBranch:  true,
			Depth:         1,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	target := checkoutTarget{origin: remotePath, branch: testCheckoutPromotionBranch}
	writeCheckoutFile(t, checkoutPath, executorCommitFile, testCheckoutInitialContent)
	commit, err := target.verify(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}

	if commit.Hash != initial {
		t.Fatalf("verified commit = %s, want promotion commit %s", commit.Hash, initial)
	}

	if err := target.verifyPlannedCheckout(t.Context(), repo, initial); err != nil {
		t.Fatalf("verify saved plan after remote main advanced: %v", err)
	}

	t.Run(
		"tracked worktree edits block saved plan",
		func(t *testing.T) {
			writeCheckoutFile(t, checkoutPath, testCheckoutFile, testCheckoutUpdatedContent)
			err := target.verifyPlannedCheckout(t.Context(), repo, initial)
			if !errors.Is(err, errDirtyCheckout) {
				t.Fatalf("verify edited checkout: %v", err)
			}

			writeCheckoutFile(t, checkoutPath, testCheckoutFile, testCheckoutInitialContent)
		},
	)

	t.Run(
		"remote promotion mismatch blocks saved plan",
		func(t *testing.T) {
			setCheckoutReference(t, remote, promotion, updated)
			if err := target.verifyPlannedCheckout(t.Context(), repo, initial); !errors.Is(
				err,
				errCheckoutPromotion,
			) {
				t.Fatalf("verify after promotion advanced: %v", err)
			}
		},
	)
}

func TestCheckoutRejectsPromotionFromMergedSideBranch(t *testing.T) {
	remotePath := t.TempDir()
	main := plumbing.NewBranchReferenceName(mainBranch)
	remote, err := git.PlainInitWithOptions(
		remotePath,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{DefaultBranch: main},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	initial := commitCheckoutFile(t, remote, remotePath, testCheckoutInitialContent)
	side := commitCheckoutFile(t, remote, remotePath, testCheckoutDivergedContent)
	promotion := plumbing.NewBranchReferenceName(testCheckoutPromotionBranch)
	setCheckoutReference(t, remote, promotion, side)
	commitCheckoutFile(t, remote, remotePath, testCheckoutUpdatedContent, initial, side)

	checkoutPath := t.TempDir()
	repo, err := git.PlainClone(
		checkoutPath,
		false,
		&git.CloneOptions{
			URL:           remotePath,
			ReferenceName: promotion,
			SingleBranch:  true,
			Depth:         1,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	target := checkoutTarget{origin: remotePath, branch: testCheckoutPromotionBranch}
	if _, err := target.verify(t.Context(), repo); !errors.Is(err, errCheckoutMain) {
		t.Fatalf("verify promotion outside first-parent history: %v", err)
	}
}

func setCheckoutReference(
	t *testing.T,
	repo *git.Repository,
	ref plumbing.ReferenceName,
	hash plumbing.Hash,
) {
	t.Helper()
	if err := repo.Storer.SetReference(plumbing.NewHashReference(ref, hash)); err != nil {
		t.Fatal(err)
	}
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
	parents ...plumbing.Hash,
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
			Author:  &object.Signature{Name: testCheckoutAuthor, Email: testCheckoutEmail},
			Parents: parents,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	return hash
}
