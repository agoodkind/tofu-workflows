package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/storage/memory"
)

const (
	publicationNamespace = "refs/tags/terrakube-pending/"
	localPublicationName = "terrakube-publication"
)

var (
	errPublicationToken = errors.New(
		promotionTokenEnv + " is required to read pending publications",
	)
	errPublicationClaim = errors.New(
		"reconcile the pending Terrakube publication before submitting another job",
	)
	errPublicationTip = errors.New(
		"pending Terrakube publication does not match the remote promotion branch",
	)
)

// publicationStorage shares checkout objects and keeps push refs in memory.
type publicationStorage struct {
	storer.EncodedObjectStorer
	memory.ReferenceStorage
	storer.ShallowStorer
	storer.IndexStorer
	config.ConfigStorer
	storage.ModuleStorer
}

type publicationRemote struct {
	remote    *git.Remote
	storage   storage.Storer
	branch    plumbing.ReferenceName
	namespace string
	auth      transport.AuthMethod
}

type publicationClaim struct {
	id  string
	ref *plumbing.Reference
}

// ClaimPublication records a pending Terrakube submission.
//
// It creates a Git tag only when the remote promotion still matches revision.
//
// For example, claim a publication before submitting a job for revision.
//
//	err := source.ClaimPublication(ctx, revision, "12345-2")
func (source gitSource) ClaimPublication(ctx context.Context, revision, publication string) error {
	if !isCanonicalCommit(revision) || !publicationID.MatchString(publication) {
		return errPublication
	}

	target, err := source.publicationRemote()
	if err != nil {
		return err
	}

	claim, err := target.pending(ctx)
	if err != nil {
		return err
	}

	if claim.ref != nil {
		return fmt.Errorf("%w: %s", errPublicationClaim, claim.id)
	}

	claimRef := plumbing.ReferenceName(target.namespace + repoPathSeparator + publication)
	localRef := plumbing.NewBranchReferenceName(localPublicationName)
	localTracking := plumbing.NewRemoteReferenceName(git.DefaultRemoteName, localPublicationName)
	objects := target.storage
	sourceRefs := publicationStorage{
		EncodedObjectStorer: objects,
		ReferenceStorage: memory.ReferenceStorage{
			localRef:      plumbing.NewHashReference(localRef, plumbing.NewHash(revision)),
			localTracking: plumbing.NewHashReference(localTracking, plumbing.ZeroHash),
		},
		ShallowStorer: objects,
		IndexStorer:   objects,
		ConfigStorer:  objects,
		ModuleStorer:  objects,
	}
	remote := git.NewRemote(sourceRefs, target.remote.Config())
	err = remote.PushContext(
		ctx,
		&git.PushOptions{
			Auth: target.auth,
			RefSpecs: []config.RefSpec{
				config.RefSpec(localRef.String() + refSpecSeparator + claimRef.String()),
			},
			RequireRemoteRefs: []config.RefSpec{
				config.RefSpec(revision + refSpecSeparator + target.branch.String()),
			},
			ForceWithLease: &git.ForceWithLease{RefName: claimRef, Hash: plumbing.ZeroHash},
		},
	)
	if err != nil {
		slog.ErrorContext(ctx, "record pending publication", "err", err)

		return fmt.Errorf("record pending publication %s: %w", publication, err)
	}

	return nil
}

// PendingPublication reads an unconfirmed submission from the Git remote.
//
// It checks the workspace's promotion branch before accepting a tag.
// For example, inspect the workspace before submitting a job.
//
//	pending, err := source.PendingPublication(ctx)
func (source gitSource) PendingPublication(ctx context.Context) (string, error) {
	target, err := source.publicationRemote()
	if err != nil {
		return "", err
	}

	claim, err := target.pending(ctx)

	return claim.id, err
}

// ReleasePublication removes a confirmed publication claim.
//
// It deletes only a tag whose Git object still matches the observed claim.
//
// For example, clear a verified request after finding its Terrakube job.
//
//	err := source.ReleasePublication(ctx, "12345-2")
func (source gitSource) ReleasePublication(ctx context.Context, publication string) error {
	if !publicationID.MatchString(publication) {
		return errPublication
	}

	target, err := source.publicationRemote()
	if err != nil {
		return err
	}

	claim, err := target.pending(ctx)
	if err != nil || claim.ref == nil {
		return err
	}

	if claim.id != publication {
		return fmt.Errorf("%w: expected %s, found %s", errPublicationClaim, publication, claim.id)
	}

	reference := claim.ref.Name().String()
	if err := target.remote.PushContext(
		ctx,
		&git.PushOptions{
			Auth:     target.auth,
			RefSpecs: []config.RefSpec{config.RefSpec(refSpecSeparator + reference)},
			RequireRemoteRefs: []config.RefSpec{
				config.RefSpec(claim.ref.Hash().String() + refSpecSeparator + reference),
			},
		},
	); err != nil {
		slog.ErrorContext(ctx, "release pending publication", "err", err)

		return fmt.Errorf("release pending publication %s: %w", publication, err)
	}

	return nil
}

func (source gitSource) publicationRemote() (publicationRemote, error) {
	branch, verbatim := strings.CutPrefix(source.Branch, promotionBranchPrefix)
	if !verbatim || !slug.MatchString(branch) {
		return publicationRemote{}, errPublication
	}

	repo, err := source.openCheckout(false)
	if err != nil {
		return publicationRemote{}, err
	}

	remote, err := repo.Remote(git.DefaultRemoteName)
	if err != nil {
		slog.Error("read publication origin", "err", err)

		return publicationRemote{}, fmt.Errorf("read publication origin: %w", err)
	}

	urls := remote.Config().URLs
	if len(urls) != 1 {
		return publicationRemote{}, errPromotionOrigin
	}

	target := publicationRemote{
		remote:    remote,
		storage:   repo.Storer,
		branch:    plumbing.NewBranchReferenceName(source.Branch),
		namespace: publicationNamespace + branch,
	}
	if source.allowLocalRemote && filepath.IsAbs(urls[0]) {
		return target, nil
	}

	if !matchesPromotionRepository(urls[0], source.expectedOrigin) {
		return publicationRemote{}, errPromotionOrigin
	}

	token := source.promotionToken()
	if token == "" {
		return publicationRemote{}, errPublicationToken
	}

	target.auth = &githttp.BasicAuth{Username: githubAppUser, Password: token}

	return target, nil
}

func (target publicationRemote) pending(ctx context.Context) (publicationClaim, error) {
	refs, err := target.remote.ListContext(
		ctx,
		&git.ListOptions{Auth: target.auth, PeelingOption: git.AppendPeeled},
	)
	if err != nil {
		slog.ErrorContext(ctx, "read pending publication refs", "err", err)

		return publicationClaim{}, fmt.Errorf("read pending publication refs: %w", err)
	}

	var claim publicationClaim
	var tip plumbing.Hash

	for _, reference := range refs {
		if reference.Name() == target.branch {
			tip = reference.Hash()

			continue
		}

		name := reference.Name().String()
		publication, ok := strings.CutPrefix(name, target.namespace+repoPathSeparator)
		if !ok && name != target.namespace {
			continue
		}

		if !publicationID.MatchString(publication) || reference.Type() != plumbing.HashReference ||
			reference.Hash().IsZero() ||
			claim.ref != nil {
			return publicationClaim{}, fmt.Errorf(
				"%w: invalid or multiple refs in %s",
				errPublicationClaim,
				target.namespace,
			)
		}

		claim = publicationClaim{id: publication, ref: reference}
	}

	if claim.ref != nil && claim.ref.Hash() != tip {
		return publicationClaim{}, errPublicationTip
	}

	return claim, nil
}
