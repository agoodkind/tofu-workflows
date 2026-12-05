package terrakubequeue

import (
	"errors"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/file"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
)

const (
	claimTestOtherPublication = "12346-1"
	claimTestReference        = publicationNamespace + queueTestTarget + repoPathSeparator + testPublication
	claimTestOtherReference   = publicationNamespace + queueTestTarget + repoPathSeparator + claimTestOtherPublication
)

func TestPendingPublicationProtectsRemoteWorkspace(t *testing.T) {
	source, remote, revision := publicationFixture(t)
	ctx := t.Context()

	if pending, err := source.PendingPublication(ctx); err != nil || pending != "" {
		t.Fatalf("empty publication: %q, %v", pending, err)
	}

	if err := source.ClaimPublication(ctx, testRevision, testPublication); err == nil {
		t.Fatal("stale Configs revision acquired a claim")
	}

	if err := source.ClaimPublication(ctx, revision.String(), testPublication); err != nil {
		t.Fatal(err)
	}

	stored, err := remote.Reference(claimTestReference, false)
	if err != nil || stored.Hash() != revision {
		t.Fatalf("publication ref = %v, want %s: %v", stored, revision, err)
	}

	if pending, err := source.PendingPublication(ctx); err != nil || pending != testPublication {
		t.Fatalf("pending publication: %q, %v", pending, err)
	}

	if err := source.ClaimPublication(
		ctx,
		revision.String(),
		claimTestOtherPublication,
	); !errors.Is(err, errPublicationClaim) {
		t.Fatalf("second publication did not fail closed: %v", err)
	}

	if err := source.ReleasePublication(ctx, claimTestOtherPublication); !errors.Is(
		err,
		errPublicationClaim,
	) {
		t.Fatalf("wrong publication released a claim: %v", err)
	}

	extra := plumbing.NewHashReference(claimTestOtherReference, revision)
	if err := remote.Storer.SetReference(extra); err != nil {
		t.Fatal(err)
	}

	if _, err := source.PendingPublication(ctx); !errors.Is(err, errPublicationClaim) {
		t.Fatalf("multiple publications did not fail closed: %v", err)
	}

	if err := remote.Storer.RemoveReference(extra.Name()); err != nil {
		t.Fatal(err)
	}

	if err := source.ReleasePublication(ctx, testPublication); err != nil {
		t.Fatal(err)
	}

	if _, err := remote.Reference(claimTestReference, false); !errors.Is(
		err,
		plumbing.ErrReferenceNotFound,
	) {
		t.Fatalf("publication ref still exists: %v", err)
	}

	if pending, err := source.PendingPublication(ctx); err != nil || pending != "" {
		t.Fatalf("released publication: %q, %v", pending, err)
	}
}

func publicationFixture(t *testing.T) (gitSource, *git.Repository, plumbing.Hash) {
	t.Helper()

	remotePath := t.TempDir()
	remote, err := git.PlainInit(remotePath, true)
	if err != nil {
		t.Fatal(err)
	}

	local := t.TempDir()
	repo, err := git.PlainInit(local, false)
	if err != nil {
		t.Fatal(err)
	}

	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	revision, err := worktree.Commit(
		"Initialize publication fixture",
		&git.CommitOptions{
			AllowEmptyCommits: true,
			Author: &object.Signature{
				Name:  "Queue Test",
				Email: "queue@example.invalid",
				When:  time.Unix(0, 0),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	client.InstallProtocol("file", server.DefaultServer)
	t.Cleanup(func() { client.InstallProtocol("file", file.DefaultClient) })
	origin, err := repo.CreateRemote(&config.RemoteConfig{
		Name: git.DefaultRemoteName,
		URLs: []string{remotePath},
	})
	if err != nil {
		t.Fatal(err)
	}

	branch := plumbing.NewBranchReferenceName(queueTestBranch)
	if err := origin.PushContext(
		t.Context(),
		&git.PushOptions{
			RefSpecs: []config.RefSpec{
				config.RefSpec(revision.String() + refSpecSeparator + branch.String()),
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	return gitSource{
		Directory:        local,
		Branch:           queueTestBranch,
		allowLocalRemote: true,
	}, remote, revision
}
