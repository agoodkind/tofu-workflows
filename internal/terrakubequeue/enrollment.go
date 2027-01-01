package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	strictjson "sigs.k8s.io/json"
)

const (
	registryVersion        = 1
	registryPath           = ".github/terrakube/enrollments.json"
	httpScheme             = "http"
	appSlugPattern         = "^[a-z0-9]+(-[a-z0-9]+)*$"
	repositoryNamePattern  = "^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$"
	repositoryPathPattern  = "^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$"
	repoRootPath           = "."
	repoPathSeparator      = "/"
	parentPathComponent    = ".."
	openTofuRootPrefix     = "opentofu/"
	promotionBranchPrefix  = "terrakube/"
	appIndexPrefix         = "app:"
	repositoryIndexPrefix  = "repo:"
	targetNameIndexPrefix  = "name:"
	workspaceIDIndexPrefix = "workspace:"
	branchIndexPrefix      = "branch:"
	environmentIndexPrefix = "env:"
	workflowsDirectory     = ".github/workflows"
	ymlExtension           = ".yml"
	yamlExtension          = ".yaml"
	defaultBranch          = "main"
	releaseModeDirect      = "direct"
	releaseModePullRequest = "pull-request"
)

var (
	slug             = regexp.MustCompile(appSlugPattern)
	repoName         = regexp.MustCompile(repositoryNamePattern)
	repoPath         = regexp.MustCompile(repositoryPathPattern)
	errRegistry      = errors.New("invalid Terrakube enrollment")
	errDisabled      = errors.New("deployment is disabled or its protected environment changed")
	errReleaseBranch = errors.New("branch must be a valid Git branch name")
)

// TerrakubeConfig configures the Terrakube API endpoint, organization, job
// templates, and optional dashboard URL shared by enrolled workspaces.
//
// Validation requires canonical UUIDs for OrganizationID, TemplateID, and any
// non-empty PlanTemplateID, and HTTP or HTTPS URLs without credentials, query
// parameters, or fragments for APIURL and any non-empty DashboardURL. URLs
// such as "ftp://tf.example" or "https://api.example/v1?x=1" fail validation
// when loading enrollments.
type TerrakubeConfig struct {
	APIURL         string         `json:"api_url"`
	OrganizationID string         `json:"organization_id"`
	TemplateID     string         `json:"template_id,omitempty"`
	DashboardURL   string         `json:"dashboard_url,omitempty"`
	PlanTemplateID string         `json:"plan_template_id,omitempty"`
	Templates      []TemplatePair `json:"templates,omitempty"`
}

// TemplatePair links one Terrakube apply template to its paired plan template
// and optional reviewed-override templates.
type TemplatePair struct {
	Apply         string `json:"apply"`
	Plan          string `json:"plan"`
	Protected     bool   `json:"protected,omitempty"`
	ReviewedPlan  string `json:"reviewed_plan,omitempty"`
	ReviewedApply string `json:"reviewed_apply,omitempty"`
}

// CriticalInfraConfig declares root workspaces and shared multi-tenant
// services for critical-infrastructure protection checks.
type CriticalInfraConfig struct {
	Roots          []string `json:"roots"`
	SharedServices []string `json:"shared_services,omitempty"`
}

func (pair TemplatePair) valid() bool {
	if !isCanonicalUUID(pair.Apply) || !isCanonicalUUID(pair.Plan) || pair.Apply == pair.Plan {
		return false
	}

	if pair.ReviewedPlan == "" && pair.ReviewedApply == "" {
		return true
	}

	return pair.Protected &&
		isCanonicalUUID(pair.ReviewedPlan) &&
		isCanonicalUUID(pair.ReviewedApply) &&
		pair.ReviewedPlan != pair.ReviewedApply &&
		pair.ReviewedApply != pair.Apply &&
		pair.ReviewedPlan != pair.Plan
}

func (cfg TerrakubeConfig) valid() bool {
	if !validHTTPURL(cfg.APIURL) || !isCanonicalUUID(cfg.OrganizationID) {
		return false
	}

	if cfg.DashboardURL != "" && !validHTTPURL(cfg.DashboardURL) {
		return false
	}

	if cfg.PlanTemplateID != "" && !isCanonicalUUID(cfg.PlanTemplateID) {
		return false
	}

	if len(cfg.Templates) == 0 {
		return isCanonicalUUID(cfg.TemplateID)
	}

	if cfg.TemplateID != "" && !isCanonicalUUID(cfg.TemplateID) {
		return false
	}

	seenApply := make(map[string]bool, len(cfg.Templates))
	for _, pair := range cfg.Templates {
		if !pair.valid() || seenApply[pair.Apply] {
			return false
		}

		seenApply[pair.Apply] = true
	}

	return true
}

func validHTTPURL(raw string) bool {
	if raw == "" {
		return false
	}

	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != httpScheme && parsed.Scheme != httpsScheme) ||
		parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return false
	}

	return true
}

type registry struct {
	Version         int                  `json:"version"`
	Terrakube       *TerrakubeConfig     `json:"terrakube,omitempty"`
	CriticalInfra   *CriticalInfraConfig `json:"critical_infra,omitempty"`
	DependencyRules []dependencyRule     `json:"dependency_rules,omitempty"`
	Apps            []application        `json:"apps"`
}

type enrollment struct {
	terrakube          *TerrakubeConfig
	criticalInfra      *CriticalInfraConfig
	criticalWorkspaces map[string]bool
	apps               []application
	targets            []Target
}
type application struct {
	Name        string          `json:"name"`
	Repository  string          `json:"repository"`
	Deployments []Target        `json:"deployments"`
	Release     *releaseAdapter `json:"release,omitempty"`
}
type releaseAdapter struct {
	Adapter      string `json:"adapter"`
	SourceBranch string `json:"source_branch"`
	Workflow     string `json:"workflow"`
}

// Target identifies an enrolled deployment workspace.
type Target struct {
	Name             string   `json:"name"`
	Root             string   `json:"root"`
	WorkspaceID      string   `json:"workspace_id,omitempty"`
	Branch           string   `json:"promotion_branch,omitempty"`
	Environment      string   `json:"environment,omitempty"`
	Enabled          *bool    `json:"enabled"`
	Shared           []string `json:"shared_inputs"`
	DependsOn        []string `json:"depends_on"`
	RuntimeDependsOn []string `json:"runtime_depends_on,omitempty"`
	ReleaseManifest  string   `json:"release_manifest,omitempty"`
	ReleaseMode      string   `json:"release_mode,omitempty"`
}

func validRepoPath(value string) bool {
	components := strings.Split(strings.ToLower(value), repoPathSeparator)

	return repoPath.MatchString(value) && path.Clean(value) == value && value != repoRootPath &&
		!slices.Contains(
			components,
			parentPathComponent,
		) && !slices.Contains(components, git.GitDirName)
}

func (entry Target) valid(requireDependsOn bool) bool {
	if !slug.MatchString(entry.Name) || entry.Enabled == nil || entry.Shared == nil {
		return false
	}

	if requireDependsOn && entry.DependsOn == nil {
		return false
	}

	if !validRepoPath(entry.Root) || !strings.HasPrefix(entry.Root, openTofuRootPrefix) {
		return false
	}

	if !entry.validIdentity() || !entry.validRelease() {
		return false
	}

	shared := map[string]bool{}

	for _, input := range entry.Shared {
		if !validRepoPath(input) || shared[input] {
			return false
		}

		shared[input] = true
	}

	return entry.validDependencies() && entry.validRuntimeDependencies()
}

func (entry Target) validDependencies() bool {
	seen := make(map[string]bool, len(entry.DependsOn))

	for _, dependency := range entry.DependsOn {
		if !slug.MatchString(dependency) || dependency == entry.Name || seen[dependency] {
			return false
		}

		seen[dependency] = true
	}

	return true
}

func (entry Target) validRuntimeDependencies() bool {
	seen := make(map[string]bool, len(entry.RuntimeDependsOn))

	for _, dependency := range entry.RuntimeDependsOn {
		if !slug.MatchString(dependency) || dependency == entry.Name || seen[dependency] {
			return false
		}

		seen[dependency] = true
	}

	return true
}

func (entry Target) validIdentity() bool {
	if entry.WorkspaceID != "" && !isCanonicalUUID(entry.WorkspaceID) {
		return false
	}

	if entry.WorkspaceID == "" && (entry.Branch == "" || entry.Environment == "") {
		return false
	}

	if entry.Environment != "" && !slug.MatchString(entry.Environment) {
		return false
	}

	if entry.Branch != "" {
		branch, ok := strings.CutPrefix(entry.Branch, promotionBranchPrefix)
		if !ok || !slug.MatchString(branch) {
			return false
		}
	}

	return true
}

func (entry Target) validRelease() bool {
	if entry.ReleaseManifest == "" && entry.ReleaseMode == "" {
		return true
	}

	if entry.ReleaseManifest == "" || entry.ReleaseMode == "" {
		return false
	}

	if entry.ReleaseMode != releaseModeDirect && entry.ReleaseMode != releaseModePullRequest {
		return false
	}

	return validRepoPath(entry.ReleaseManifest) &&
		strings.HasPrefix(entry.ReleaseManifest, entry.Root+repoPathSeparator) &&
		strings.HasSuffix(entry.ReleaseManifest, jsonExtension)
}

func (catalog registry) targets() ([]Target, error) {
	return catalog.parseTargets(true)
}

func (catalog registry) parseTargets(requireDependsOn bool) ([]Target, error) {
	if catalog.Version != registryVersion || catalog.Apps == nil {
		return nil, errRegistry
	}

	if catalog.Terrakube != nil && !catalog.Terrakube.valid() {
		return nil, errRegistry
	}

	used := map[string]bool{}
	result := []Target{}

	for _, app := range catalog.Apps {
		repo := strings.ToLower(app.Repository)
		if !slug.MatchString(app.Name) || !repoName.MatchString(repo) ||
			used[appIndexPrefix+app.Name] ||
			used[repositoryIndexPrefix+repo] ||
			len(app.Deployments) == 0 {
			return nil, errRegistry
		}

		if app.Release != nil && !app.Release.valid() {
			return nil, errRegistry
		}

		used[appIndexPrefix+app.Name] = true
		used[repositoryIndexPrefix+repo] = true

		for _, entry := range app.Deployments {
			if !entry.valid(requireDependsOn) || targetConflicts(used, entry, repo) {
				return nil, errRegistry
			}

			for _, existing := range result {
				if overlaps(entry.Root, existing.Root) {
					return nil, errRegistry
				}
			}

			recordTargetKeys(used, entry, repo)
			result = append(result, entry)
		}
	}

	if !independentRoots(result) {
		return nil, errRegistry
	}

	if !validDependencyGraph(result) {
		return nil, errRegistry
	}

	if !validDependencyRules(catalog.DependencyRules, result) {
		return nil, errRegistry
	}

	if !validRuntimeDependencyTargets(result) ||
		!validCriticalInfra(catalog.CriticalInfra, result) {
		return nil, errRegistry
	}

	return result, nil
}

func validRuntimeDependencyTargets(entries []Target) bool {
	known := make(map[string]bool, len(entries))
	for _, entry := range entries {
		known[entry.Name] = true
	}

	for _, entry := range entries {
		for _, dependency := range entry.RuntimeDependsOn {
			if !known[dependency] {
				return false
			}
		}
	}

	return true
}

func validCriticalInfra(cfg *CriticalInfraConfig, entries []Target) bool {
	if cfg == nil {
		return true
	}

	known := make(map[string]bool, len(entries))
	for _, entry := range entries {
		known[entry.Name] = true
	}

	if !validWorkspaceNames(cfg.Roots, known, false) ||
		!validWorkspaceNames(cfg.SharedServices, known, true) {
		return false
	}

	for _, root := range cfg.Roots {
		if slices.Contains(cfg.SharedServices, root) {
			return false
		}
	}

	return true
}

func computeCriticalWorkspaces(targets []Target, cfg *CriticalInfraConfig) map[string]bool {
	if cfg == nil {
		return nil
	}

	byName := make(map[string]Target, len(targets))
	for _, target := range targets {
		byName[target.Name] = target
	}

	shared := make(map[string]bool, len(cfg.SharedServices))
	for _, name := range cfg.SharedServices {
		shared[name] = true
	}

	critical := make(map[string]bool, len(cfg.Roots))
	queue := slices.Clone(cfg.Roots)

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if critical[current] || shared[current] {
			continue
		}

		critical[current] = true

		entry := byName[current]
		for _, dep := range entry.DependsOn {
			if !critical[dep] && !shared[dep] {
				queue = append(queue, dep)
			}
		}

		for _, dep := range entry.RuntimeDependsOn {
			if !critical[dep] && !shared[dep] {
				queue = append(queue, dep)
			}
		}
	}

	return critical
}

func (release releaseAdapter) valid() bool {
	return slug.MatchString(release.Adapter) && validRepoPath(release.SourceBranch) &&
		validRepoPath(release.Workflow) &&
		path.Dir(release.Workflow) == workflowsDirectory &&
		slices.Contains([]string{ymlExtension, yamlExtension}, path.Ext(release.Workflow))
}

func (entry Target) environmentKey(repo string) string {
	if entry.ReleaseManifest != "" && entry.Branch == "" {
		return environmentIndexPrefix + repo + "/" + entry.releaseEnvironment()
	}

	return environmentIndexPrefix + entry.Environment
}

func (entry Target) releaseEnvironment() string {
	if entry.Environment != "" {
		return entry.Environment
	}

	return entry.Name
}

func targetConflicts(used map[string]bool, entry Target, repo string) bool {
	if used[targetNameIndexPrefix+entry.Name] {
		return true
	}

	if entry.WorkspaceID != "" && used[workspaceIDIndexPrefix+entry.WorkspaceID] {
		return true
	}

	if entry.Branch != "" && used[branchIndexPrefix+entry.Branch] {
		return true
	}

	return used[entry.environmentKey(repo)]
}

func recordTargetKeys(used map[string]bool, entry Target, repo string) {
	used[targetNameIndexPrefix+entry.Name] = true
	if entry.WorkspaceID != "" {
		used[workspaceIDIndexPrefix+entry.WorkspaceID] = true
	}

	if entry.Branch != "" {
		used[branchIndexPrefix+entry.Branch] = true
	}

	if entry.Environment != "" || entry.ReleaseManifest != "" {
		used[entry.environmentKey(repo)] = true
	}
}

func independentRoots(entries []Target) bool {
	for _, entry := range entries {
		for _, input := range entry.Shared {
			for _, other := range entries {
				if other.Root != entry.Root && overlaps(input, other.Root) {
					return false
				}
			}
		}
	}

	return true
}

func validDependencyGraph(entries []Target) bool {
	byName := make(map[string]Target, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}

	inDegree := make(map[string]int, len(entries))
	dependents := make(map[string][]string, len(entries))

	for _, entry := range entries {
		for _, dependency := range entry.DependsOn {
			if _, ok := byName[dependency]; !ok {
				return false
			}

			inDegree[entry.Name]++
			dependents[dependency] = append(dependents[dependency], entry.Name)
		}
	}

	queue := make([]string, 0, len(entries))
	for _, entry := range entries {
		if inDegree[entry.Name] == 0 {
			queue = append(queue, entry.Name)
		}
	}

	visited := 0

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		visited++

		for _, next := range dependents[current] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}

	return visited == len(entries)
}

func overlaps(left, right string) bool {
	return left == right || strings.HasPrefix(left, right+repoPathSeparator) ||
		strings.HasPrefix(right, left+repoPathSeparator)
}

func readEnrollment(ctx context.Context, checkout string) (enrollment, error) {
	return readEnrollmentAtBranch(ctx, checkout, defaultBranch)
}

func readEnrollmentAtBranch(
	ctx context.Context,
	checkout string,
	branch string,
) (enrollment, error) {
	if !validBranchName(branch) {
		return enrollment{}, errReleaseBranch
	}

	source := gitSource{Directory: checkout}
	repo, err := source.repository()
	if err != nil {
		return enrollment{}, err
	}

	ref := plumbing.NewRemoteReferenceName(git.DefaultRemoteName, branch)
	commit, err := commitAtRef(repo, ref)
	if err != nil {
		return enrollment{}, err
	}

	return readEnrollmentFromCommit(ctx, commit)
}

func readEnrollmentAtCommit(
	ctx context.Context,
	checkout string,
	commitSHA string,
) (enrollment, error) {
	sha := canonicalCommit(commitSHA)
	if sha == "" {
		return enrollment{}, errRevision
	}

	source := gitSource{Directory: checkout}
	repo, err := source.repository()
	if err != nil {
		return enrollment{}, err
	}

	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		slog.ErrorContext(ctx, "read enrollment commit", "commit", sha, "err", err)

		return enrollment{}, fmt.Errorf("read enrollment commit %s: %w", sha, err)
	}

	return readEnrollmentFromCommit(ctx, commit)
}

func readEnrollmentFromCommit(ctx context.Context, commit *object.Commit) (enrollment, error) {
	return readEnrollmentFromCommitWithPolicy(ctx, commit, true)
}

func readHistoricalEnrollmentFromCommit(
	ctx context.Context,
	commit *object.Commit,
) (enrollment, error) {
	return readEnrollmentFromCommitWithPolicy(ctx, commit, false)
}

func readEnrollmentFromCommitWithPolicy(
	ctx context.Context,
	commit *object.Commit,
	requireDependsOn bool,
) (enrollment, error) {
	tree, err := commit.Tree()
	if err != nil {
		return enrollment{}, fmt.Errorf("read tree at %s: %w", commit.Hash, err)
	}

	data, err := trackedContents(tree, registryPath)
	if err != nil {
		return enrollment{}, err
	}

	var catalog registry
	issues, decodeErr := strictjson.UnmarshalStrict([]byte(data), &catalog)
	if err := errors.Join(append(issues, decodeErr)...); err != nil {
		slog.ErrorContext(ctx, "read deployment enrollments", "err", err)

		return enrollment{}, fmt.Errorf("decode reviewed enrollments: %w", err)
	}

	targets, err := catalog.parseTargets(requireDependsOn)
	if err != nil {
		return enrollment{}, err
	}

	for _, entry := range targets {
		_, err := tree.Tree(entry.Root)
		if err != nil {
			return enrollment{}, fmt.Errorf(
				"read enrolled root %s at %s: %w",
				entry.Root,
				commit.Hash,
				err,
			)
		}
	}

	if requireDependsOn && len(catalog.DependencyRules) > 0 {
		source := gitTreeRuleSource{rootTree: tree}
		targets, err = resolveDependencyRules(ctx, source, targets, catalog.DependencyRules)
		if err != nil {
			return enrollment{}, err
		}
	}

	return enrollment{
		terrakube:          catalog.Terrakube,
		criticalInfra:      catalog.CriticalInfra,
		criticalWorkspaces: computeCriticalWorkspaces(targets, catalog.CriticalInfra),
		apps:               catalog.Apps,
		targets:            targets,
	}, nil
}

func validBranchName(branch string) bool {
	if !validRepoPath(branch) {
		return false
	}

	return plumbing.NewBranchReferenceName(branch).Validate() == nil
}

func readTargets(ctx context.Context, checkout string) ([]Target, error) {
	loaded, err := readEnrollment(ctx, checkout)
	if err != nil {
		return nil, err
	}

	return loaded.targets, nil
}
