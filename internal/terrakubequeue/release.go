package terrakubequeue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"strings"

	strictjson "sigs.k8s.io/json"
)

const (
	releaseCommitField      = "commit"
	releaseDigestKeyPattern = "^[a-z][a-z0-9_]*$"
	releaseDigestValPattern = "^sha256:[0-9a-f]{64}$"
	releaseBranchPrefix     = "release/"
	releaseJSONIndent       = "  "
	releaseCommitMessageFmt = "Update %s release to %s"
	releasePRBodyFmt        = "Updates `%s` for `%s` to `%s@%s`.\n"
)

var (
	digestKeyPattern   = regexp.MustCompile(releaseDigestKeyPattern)
	digestValuePattern = regexp.MustCompile(releaseDigestValPattern)

	errInvalidSourceRepository = errors.New(
		"source repository must be a GitHub owner/repository name",
	)
	errInvalidReleaseRepository = errors.New(
		"target repository must be a GitHub owner/repository name",
	)
	errInvalidReleaseCommit = errors.New(
		"commit must be a 40-character lowercase hexadecimal SHA",
	)
	errEmptyReleaseDigests = errors.New(
		"digests must be a non-empty JSON object of digest entries",
	)
	errInvalidDigestKey = errors.New(
		"digest key must match ^[a-z][a-z0-9_]*$ and cannot be commit",
	)
	errInvalidDigestValue = errors.New("digest value must match ^sha256:[0-9a-f]{64}$")
	errReleaseAppNotFound = errors.New(
		"source repository is not enrolled in reviewed enrollments",
	)
	errReleaseNoDeployments = errors.New(
		"enrolled application has no enabled deployment with a release manifest",
	)
	errReleaseManifestNotFound = errors.New("release manifest was not found on branch")
	errBaseBranchNotFound      = errors.New("target branch was not found in repository")
)

// ReleaseUpdateRequest configures a release manifest update for enrolled
// deployments of one source application repository.
type ReleaseUpdateRequest struct {
	Directory        string
	Repository       string
	Branch           string
	SourceRepository string
	Commit           string
	Digests          map[string]string
}

type validatedReleaseRequest struct {
	directory        string
	repository       string
	branch           string
	sourceRepository string
	commit           string
	digests          map[string]string
}

// ParseReleaseDigests decodes and validates a JSON object mapping digest keys
// to canonical SHA-256 image digests.
//
// Each key must use lowercase snake_case, cannot be "commit", and must map to
// a "sha256:<64 lowercase hex>" value. Duplicate JSON keys, non-object JSON,
// and empty objects return an error.
//
// Example: parse a valid digest object containing two image digests.
//
//	digests, err := terrakubequeue.ParseReleaseDigests(
//		`{"app_digest":"sha256:` + strings.Repeat("a", 64) + `"}`,
//	)
//	fmt.Println(err, len(digests)) // <nil> 1
func ParseReleaseDigests(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errEmptyReleaseDigests
	}

	var digests map[string]string
	issues, decodeErr := strictjson.UnmarshalStrict([]byte(trimmed), &digests)
	if err := errors.Join(append(issues, decodeErr)...); err != nil {
		slog.Error("decode release digests", "err", err)

		return nil, fmt.Errorf("decode release digests: %w", err)
	}

	if err := validateReleaseDigests(digests); err != nil {
		return nil, err
	}

	return digests, nil
}

// UpdateRelease updates enrolled release manifest files for every enabled
// deployment matching the requested source repository.
//
// UpdateRelease loads reviewed enrollments from origin/<branch> in the local
// checkout, renders deterministic indented JSON containing the commit SHA and
// all digest entries, and updates each matching manifest through the GitHub
// API either directly on the target branch or through a release/<deployment>
// pull request.
//
// Example: update enrolled manifests for an application commit on main.
//
//	err := service.UpdateRelease(ctx, terrakubequeue.ReleaseUpdateRequest{
//		Directory:        "./configs",
//		Repository:       "org/configs",
//		Branch:           "main",
//		SourceRepository: "org/app",
//		Commit:           "0123456789abcdef0123456789abcdef01234567",
//		Digests:          map[string]string{"app_digest": "sha256:" + strings.Repeat("a", 64)},
//	})
//	fmt.Println(err) // <nil> after updating or skipping matching manifests
func (service Service) UpdateRelease(ctx context.Context, request ReleaseUpdateRequest) error {
	validated, err := validateReleaseUpdateRequest(request, service.deps.Environment)
	if err != nil {
		return err
	}

	targetContent, err := renderReleaseManifest(validated.commit, validated.digests)
	if err != nil {
		return err
	}

	loaded, err := readEnrollmentAtBranch(ctx, validated.directory, validated.branch)
	if err != nil {
		return err
	}

	deployments, err := findReleaseDeployments(loaded.apps, validated.sourceRepository)
	if err != nil {
		return err
	}

	client, err := newGitHubClient(
		service.deps.Environment,
		validated.repository,
		service.deps.HTTPClient,
	)
	if err != nil {
		return err
	}

	for _, entry := range deployments {
		if err := updateDeploymentRelease(
			ctx,
			client,
			entry,
			validated.branch,
			validated.sourceRepository,
			validated.commit,
			targetContent,
		); err != nil {
			return err
		}
	}

	return nil
}

func validateReleaseUpdateRequest(
	request ReleaseUpdateRequest,
	env func(string) string,
) (validatedReleaseRequest, error) {
	sourceRepository := strings.TrimSpace(request.SourceRepository)
	if !repoName.MatchString(sourceRepository) || !validRepoPath(sourceRepository) {
		return validatedReleaseRequest{}, errInvalidSourceRepository
	}

	commit := strings.TrimSpace(request.Commit)
	if !isCanonicalCommit(commit) {
		return validatedReleaseRequest{}, errInvalidReleaseCommit
	}

	if err := validateReleaseDigests(request.Digests); err != nil {
		return validatedReleaseRequest{}, err
	}

	branch := strings.TrimSpace(request.Branch)
	if branch == "" {
		branch = defaultBranch
	}

	if !validBranchName(branch) {
		return validatedReleaseRequest{}, errReleaseBranch
	}

	repository := strings.TrimSpace(request.Repository)
	if repository == "" && env != nil {
		repository = strings.TrimSpace(env(githubRepositoryEnv))
	}

	if !repoName.MatchString(repository) || !validRepoPath(repository) {
		return validatedReleaseRequest{}, errInvalidReleaseRepository
	}

	directory := resolveReleaseDirectory(request.Directory, env)

	return validatedReleaseRequest{
		directory:        directory,
		repository:       repository,
		branch:           branch,
		sourceRepository: sourceRepository,
		commit:           commit,
		digests:          request.Digests,
	}, nil
}

func resolveReleaseDirectory(rawDir string, env func(string) string) string {
	dir := strings.TrimSpace(rawDir)
	if dir == "" {
		dir = repoRootPath
	}

	if !filepath.IsAbs(dir) && env != nil {
		if workspace := strings.TrimSpace(env(githubWorkspaceEnv)); workspace != "" {
			dir = filepath.Join(workspace, dir)
		}
	}

	return filepath.Clean(dir)
}

func validateReleaseDigests(digests map[string]string) error {
	if len(digests) == 0 {
		return errEmptyReleaseDigests
	}

	for key, value := range digests {
		if key == releaseCommitField || !digestKeyPattern.MatchString(key) {
			slog.Error("invalid release digest key", "key", key, "err", errInvalidDigestKey)

			return fmt.Errorf("%w: %q", errInvalidDigestKey, key)
		}

		if !digestValuePattern.MatchString(value) {
			slog.Error("invalid release digest value", "key", key, "err", errInvalidDigestValue)

			return fmt.Errorf("%w for %s", errInvalidDigestValue, key)
		}
	}

	return nil
}

func renderReleaseManifest(commit string, digests map[string]string) ([]byte, error) {
	payload := make(map[string]string, len(digests)+1)
	maps.Copy(payload, digests)
	payload[releaseCommitField] = commit

	encoded, err := json.MarshalIndent(payload, "", releaseJSONIndent)
	if err != nil {
		slog.Error("encode release manifest", "err", err)

		return nil, fmt.Errorf("encode release manifest: %w", err)
	}

	return append(encoded, '\n'), nil
}

func findReleaseDeployments(apps []application, sourceRepository string) ([]Target, error) {
	for _, app := range apps {
		if !strings.EqualFold(app.Repository, sourceRepository) {
			continue
		}

		var deployments []Target

		for _, entry := range app.Deployments {
			if entry.Enabled != nil && *entry.Enabled && entry.ReleaseManifest != "" {
				deployments = append(deployments, entry)
			}
		}

		if len(deployments) == 0 {
			slog.Error(
				"no enabled deployment with release manifest",
				"source_repository",
				sourceRepository,
				"err",
				errReleaseNoDeployments,
			)

			return nil, fmt.Errorf("%w: %s", errReleaseNoDeployments, sourceRepository)
		}

		return deployments, nil
	}

	slog.Error(
		"source repository not enrolled",
		"source_repository",
		sourceRepository,
		"err",
		errReleaseAppNotFound,
	)

	return nil, fmt.Errorf("%w: %s", errReleaseAppNotFound, sourceRepository)
}

func updateDeploymentRelease(
	ctx context.Context,
	client githubClient,
	entry Target,
	branch string,
	sourceRepository string,
	commit string,
	targetContent []byte,
) error {
	current, blobSHA, found, err := client.getFileContent(ctx, entry.ReleaseManifest, branch)
	if err != nil {
		return err
	}

	if !found {
		slog.ErrorContext(
			ctx,
			"release manifest not found",
			"manifest",
			entry.ReleaseManifest,
			"branch",
			branch,
			"err",
			errReleaseManifestNotFound,
		)

		return fmt.Errorf("%w: %s on %s", errReleaseManifestNotFound, entry.ReleaseManifest, branch)
	}

	if current == string(targetContent) {
		slog.InfoContext(
			ctx,
			"release manifest already matches target release",
			"deployment",
			entry.Name,
			"manifest",
			entry.ReleaseManifest,
			"branch",
			branch,
		)

		return nil
	}

	commitMessage := fmt.Sprintf(releaseCommitMessageFmt, entry.Name, shortCommitSHA(commit))

	if entry.ReleaseMode == releaseModeDirect {
		if err := client.updateFileContent(
			ctx,
			entry.ReleaseManifest,
			branch,
			blobSHA,
			commitMessage,
			targetContent,
		); err != nil {
			return err
		}

		slog.InfoContext(
			ctx,
			"updated release manifest directly",
			"deployment",
			entry.Name,
			"manifest",
			entry.ReleaseManifest,
			"branch",
			branch,
			"commit",
			commit,
		)

		return nil
	}

	return updateDeploymentReleasePR(
		ctx,
		client,
		entry,
		branch,
		sourceRepository,
		commit,
		commitMessage,
		targetContent,
	)
}

func updateDeploymentReleasePR(
	ctx context.Context,
	client githubClient,
	entry Target,
	branch string,
	sourceRepository string,
	commit string,
	commitMessage string,
	targetContent []byte,
) error {
	baseSHA, found, err := client.getBranchSHA(ctx, branch)
	if err != nil {
		return err
	}

	if !found {
		slog.ErrorContext(
			ctx,
			"target branch not found",
			"branch",
			branch,
			"err",
			errBaseBranchNotFound,
		)

		return fmt.Errorf("%w: %s", errBaseBranchNotFound, branch)
	}

	prBranch := releaseBranchPrefix + entry.Name

	alreadyUpToDate, err := syncReleaseBranch(ctx, client, entry, prBranch, baseSHA, targetContent)
	if err != nil {
		return err
	}

	if !alreadyUpToDate {
		if err := updateBranchManifest(
			ctx,
			client,
			entry,
			prBranch,
			commitMessage,
			targetContent,
		); err != nil {
			return err
		}
	}

	return ensureReleasePR(
		ctx,
		client,
		entry,
		prBranch,
		branch,
		sourceRepository,
		commit,
		commitMessage,
	)
}

func syncReleaseBranch(
	ctx context.Context,
	client githubClient,
	entry Target,
	prBranch string,
	baseSHA string,
	targetContent []byte,
) (bool, error) {
	_, exists, err := client.getBranchSHA(ctx, prBranch)
	if err != nil {
		return false, err
	}

	if !exists {
		if err := client.createBranch(ctx, prBranch, baseSHA); err != nil {
			return false, err
		}

		return false, nil
	}

	updated, err := client.updateBranch(ctx, prBranch, baseSHA, false)
	if err != nil {
		return false, err
	}

	if updated {
		return false, nil
	}

	// Non-fast-forward means the release branch has unmerged commits. Preserve it
	// when its manifest already matches the requested release.
	current, _, found, err := client.getFileContent(ctx, entry.ReleaseManifest, prBranch)
	if err != nil {
		return false, err
	}

	if found && current == string(targetContent) {
		slog.InfoContext(
			ctx,
			"release branch manifest already matches target release",
			"deployment",
			entry.Name,
			"manifest",
			entry.ReleaseManifest,
			"branch",
			prBranch,
		)

		return true, nil
	}

	if _, err := client.updateBranch(ctx, prBranch, baseSHA, true); err != nil {
		return false, err
	}

	return false, nil
}

func updateBranchManifest(
	ctx context.Context,
	client githubClient,
	entry Target,
	prBranch string,
	commitMessage string,
	targetContent []byte,
) error {
	current, blobSHA, found, err := client.getFileContent(ctx, entry.ReleaseManifest, prBranch)
	if err != nil {
		return err
	}

	if !found {
		slog.ErrorContext(
			ctx,
			"release manifest not found on release branch",
			"manifest",
			entry.ReleaseManifest,
			"branch",
			prBranch,
			"err",
			errReleaseManifestNotFound,
		)

		return fmt.Errorf(
			"%w: %s on %s",
			errReleaseManifestNotFound,
			entry.ReleaseManifest,
			prBranch,
		)
	}

	if current == string(targetContent) {
		slog.InfoContext(
			ctx,
			"release branch manifest already matches target release",
			"deployment",
			entry.Name,
			"manifest",
			entry.ReleaseManifest,
			"branch",
			prBranch,
		)

		return nil
	}

	return client.updateFileContent(
		ctx,
		entry.ReleaseManifest,
		prBranch,
		blobSHA,
		commitMessage,
		targetContent,
	)
}

func ensureReleasePR(
	ctx context.Context,
	client githubClient,
	entry Target,
	prBranch string,
	baseBranch string,
	sourceRepository string,
	commit string,
	title string,
) error {
	existing, found, err := client.findOpenPR(ctx, prBranch, baseBranch)
	if err != nil {
		return err
	}

	if found {
		slog.InfoContext(
			ctx,
			"reusing open release pull request",
			"deployment",
			entry.Name,
			"branch",
			prBranch,
			"pr",
			existing.GetNumber(),
		)

		return nil
	}

	body := fmt.Sprintf(
		releasePRBodyFmt,
		entry.ReleaseManifest,
		entry.Name,
		sourceRepository,
		commit,
	)

	created, err := client.createPR(ctx, title, prBranch, baseBranch, body)
	if err != nil {
		return err
	}

	slog.InfoContext(
		ctx,
		"opened release pull request",
		"deployment",
		entry.Name,
		"branch",
		prBranch,
		"pr",
		created.GetNumber(),
	)

	return nil
}
