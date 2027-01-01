package terrakubequeue

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"
)

const (
	dependencyRuleFile               = "file"
	dependencyRuleFileGlob           = "file_glob"
	dependencyRuleJSONFieldWorkspace = "json_field_workspace"
	dependencyRuleModuleImport       = "module_import"
	dependencyRuleProvider           = "provider"
	dependencyRuleYAMLFieldRequires  = "yaml_field_requires"
	hclLocalsBlockType               = "locals"
	hclTerraformBlockType            = "terraform"
	hclRequiredProvidersBlockType    = "required_providers"
	hclProviderSourceAttribute       = "source"
	hclIdentifierPattern             = "^[A-Za-z_][A-Za-z0-9_-]*$"
	providerSourcePattern            = "^[a-z0-9_.-]+(/[a-z0-9_.-]+){1,2}$"
	uniqueWorkspaceMatchCount        = 1
)

var (
	hclIdentifier           = regexp.MustCompile(hclIdentifierPattern)
	providerSourcePatternRE = regexp.MustCompile(providerSourcePattern)
	errDependencyRule       = errors.New("workspace dependency rule failed")
)

type dependencyRule struct {
	Type                string              `json:"type"`
	RootPrefixes        []string            `json:"root_prefixes,omitempty"`
	ExcludeRootPrefixes []string            `json:"exclude_root_prefixes,omitempty"`
	ExcludeWorkspaces   []string            `json:"exclude_workspaces,omitempty"`
	File                string              `json:"file,omitempty"`
	Requires            []string            `json:"requires,omitempty"`
	Glob                string              `json:"glob,omitempty"`
	StripSuffix         string              `json:"strip_suffix,omitempty"`
	Field               string              `json:"field,omitempty"`
	TargetRootPrefix    string              `json:"target_root_prefix,omitempty"`
	HCLLocalAttribute   string              `json:"hcl_local_attribute,omitempty"`
	ModulePrefix        string              `json:"module_prefix,omitempty"`
	RequireMapped       bool                `json:"require_mapped,omitempty"`
	Modules             map[string][]string `json:"modules,omitempty"`
	Providers           map[string][]string `json:"providers,omitempty"`
	DefaultValue        string              `json:"default_value,omitempty"`
	Values              map[string][]string `json:"values,omitempty"`
}

func validDependencyRules(rules []dependencyRule, entries []Target) bool {
	knownTargets := make(map[string]bool, len(entries))
	for _, entry := range entries {
		knownTargets[entry.Name] = true
	}

	for _, rule := range rules {
		if !rule.valid(knownTargets) {
			return false
		}
	}

	return true
}

func (rule dependencyRule) valid(knownTargets map[string]bool) bool {
	if !validRootPrefixes(rule.RootPrefixes) ||
		!validRootPrefixes(rule.ExcludeRootPrefixes) ||
		!validWorkspaceNames(rule.ExcludeWorkspaces, knownTargets, true) {
		return false
	}

	switch rule.Type {
	case dependencyRuleFile:
		return rule.validFileRule(knownTargets)
	case dependencyRuleFileGlob:
		return rule.validFileGlobRule()
	case dependencyRuleJSONFieldWorkspace:
		return rule.validJSONFieldWorkspaceRule()
	case dependencyRuleModuleImport:
		return rule.validModuleImportRule(knownTargets)
	case dependencyRuleProvider:
		return rule.validProviderRule(knownTargets)
	case dependencyRuleYAMLFieldRequires:
		return rule.validYAMLFieldRequiresRule(knownTargets)
	default:
		return false
	}
}

func (rule dependencyRule) validFileRule(knownTargets map[string]bool) bool {
	if !validRepoPath(rule.File) || !validWorkspaceNames(rule.Requires, knownTargets, false) {
		return false
	}

	return rule.Glob == "" && rule.StripSuffix == "" && rule.Field == "" &&
		rule.TargetRootPrefix == "" && rule.HCLLocalAttribute == "" &&
		rule.ModulePrefix == "" && !rule.RequireMapped && len(rule.Modules) == 0 &&
		len(rule.Providers) == 0 && rule.DefaultValue == "" && len(rule.Values) == 0
}

func (rule dependencyRule) validFileGlobRule() bool {
	if !validFilenameGlob(rule.Glob) || strings.Contains(rule.StripSuffix, repoPathSeparator) {
		return false
	}

	return rule.File == "" && len(rule.Requires) == 0 && rule.Field == "" &&
		rule.TargetRootPrefix == "" && rule.HCLLocalAttribute == "" &&
		rule.ModulePrefix == "" && !rule.RequireMapped && len(rule.Modules) == 0 &&
		len(rule.Providers) == 0 && rule.DefaultValue == "" && len(rule.Values) == 0
}

func (rule dependencyRule) validJSONFieldWorkspaceRule() bool {
	if !validRepoPath(rule.File) || rule.Field == "" ||
		strings.TrimSpace(rule.Field) != rule.Field ||
		!validRootPrefix(rule.TargetRootPrefix) {
		return false
	}

	if rule.HCLLocalAttribute != "" && !hclIdentifier.MatchString(rule.HCLLocalAttribute) {
		return false
	}

	return len(rule.Requires) == 0 && rule.Glob == "" && rule.StripSuffix == "" &&
		rule.ModulePrefix == "" && !rule.RequireMapped && len(rule.Modules) == 0 &&
		len(rule.Providers) == 0 && rule.DefaultValue == "" && len(rule.Values) == 0
}

func (rule dependencyRule) validModuleImportRule(knownTargets map[string]bool) bool {
	if rule.File != "" || len(rule.Requires) > 0 || rule.Glob != "" || rule.StripSuffix != "" ||
		rule.Field != "" || rule.TargetRootPrefix != "" || rule.HCLLocalAttribute != "" ||
		len(rule.Providers) > 0 || rule.DefaultValue != "" || len(rule.Values) > 0 {
		return false
	}

	if rule.ModulePrefix != "" && !validRootPrefix(rule.ModulePrefix) {
		return false
	}

	if rule.RequireMapped && rule.ModulePrefix == "" {
		return false
	}

	if len(rule.Modules) == 0 && !rule.RequireMapped {
		return false
	}

	for modulePath, required := range rule.Modules {
		if !validRepoPath(modulePath) || required == nil ||
			!validWorkspaceNames(required, knownTargets, true) {
			return false
		}

		if rule.ModulePrefix != "" && !strings.HasPrefix(modulePath, rule.ModulePrefix) {
			return false
		}
	}

	return true
}

func (rule dependencyRule) validProviderRule(knownTargets map[string]bool) bool {
	if rule.File != "" || len(rule.Requires) > 0 || rule.Glob != "" || rule.StripSuffix != "" ||
		rule.Field != "" || rule.TargetRootPrefix != "" || rule.HCLLocalAttribute != "" ||
		rule.ModulePrefix != "" || rule.RequireMapped || len(rule.Modules) > 0 ||
		len(rule.Providers) == 0 || rule.DefaultValue != "" || len(rule.Values) > 0 {
		return false
	}

	for source, required := range rule.Providers {
		if !providerSourcePatternRE.MatchString(source) || required == nil ||
			!validWorkspaceNames(required, knownTargets, true) {
			return false
		}
	}

	return true
}

func validRootPrefix(prefix string) bool {
	trimmed, ok := strings.CutSuffix(prefix, repoPathSeparator)

	return ok && validRepoPath(trimmed)
}

func validRootPrefixes(prefixes []string) bool {
	seen := make(map[string]bool, len(prefixes))

	for _, prefix := range prefixes {
		if !validRootPrefix(prefix) || seen[prefix] {
			return false
		}

		seen[prefix] = true
	}

	return true
}

func validWorkspaceNames(names []string, knownTargets map[string]bool, allowEmpty bool) bool {
	if !allowEmpty && len(names) == 0 {
		return false
	}

	seen := make(map[string]bool, len(names))

	for _, name := range names {
		if !slug.MatchString(name) || !knownTargets[name] || seen[name] {
			return false
		}

		seen[name] = true
	}

	return true
}

func validFilenameGlob(pattern string) bool {
	if pattern == "" || pattern == repoRootPath || pattern == parentPathComponent ||
		strings.Contains(pattern, repoPathSeparator) {
		return false
	}

	_, err := path.Match(pattern, "")

	return err == nil
}

func (rule dependencyRule) appliesTo(target Target) bool {
	if slices.Contains(rule.ExcludeWorkspaces, target.Name) {
		return false
	}

	if hasAnyPrefix(target.Root, rule.ExcludeRootPrefixes) {
		return false
	}

	if len(rule.RootPrefixes) > 0 && !hasAnyPrefix(target.Root, rule.RootPrefixes) {
		return false
	}

	return true
}

func hasAnyPrefix(value string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}

	return false
}

type ruleDirEntry struct {
	name  string
	isDir bool
}

type ruleSource interface {
	readDir(ctx context.Context, relDir string) ([]ruleDirEntry, error)
	readFile(ctx context.Context, relPath string) ([]byte, bool, error)
	moduleDirs(ctx context.Context, target Target) ([]string, error)
}

type diskRuleSource struct {
	repoDir            string
	moduleDirsByTarget map[string][]string
}

func (source diskRuleSource) readDir(ctx context.Context, relDir string) ([]ruleDirEntry, error) {
	diskDir := filepath.Join(source.repoDir, filepath.FromSlash(relDir))

	entries, err := os.ReadDir(diskDir)
	if err != nil {
		slog.ErrorContext(ctx, "read workspace directory", "dir", relDir, "err", err)

		return nil, fmt.Errorf("read directory %s: %w", relDir, err)
	}

	result := make([]ruleDirEntry, 0, len(entries))
	for _, entry := range entries {
		result = append(result, ruleDirEntry{name: entry.Name(), isDir: entry.IsDir()})
	}

	return result, nil
}

func (source diskRuleSource) readFile(
	ctx context.Context,
	relPath string,
) ([]byte, bool, error) {
	diskPath := filepath.Join(source.repoDir, filepath.FromSlash(relPath))

	info, err := os.Stat(diskPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}

	if err != nil {
		slog.ErrorContext(ctx, "stat workspace file", "path", relPath, "err", err)

		return nil, false, fmt.Errorf("stat %s: %w", relPath, err)
	}

	if info.IsDir() {
		return nil, false, nil
	}

	data, err := os.ReadFile(diskPath)
	if err != nil {
		slog.ErrorContext(ctx, "read workspace file", "path", relPath, "err", err)

		return nil, false, fmt.Errorf("read %s: %w", relPath, err)
	}

	return data, true, nil
}

func (source diskRuleSource) moduleDirs(ctx context.Context, target Target) ([]string, error) {
	if dirs, ok := source.moduleDirsByTarget[target.Name]; ok {
		return dirs, nil
	}

	dependencies, err := modulePathsFromDir(ctx, source.repoDir, target.Root)
	if err != nil {
		return nil, err
	}

	return dependencies.directories, nil
}

type gitTreeRuleSource struct {
	rootTree *object.Tree
}

func (source gitTreeRuleSource) readDir(
	ctx context.Context,
	relDir string,
) ([]ruleDirEntry, error) {
	tree, err := source.rootTree.Tree(relDir)
	if err != nil {
		slog.ErrorContext(ctx, "read Git tree directory", "dir", relDir, "err", err)

		return nil, fmt.Errorf("read tree %s: %w", relDir, err)
	}

	result := make([]ruleDirEntry, 0, len(tree.Entries))
	for _, entry := range tree.Entries {
		result = append(
			result,
			ruleDirEntry{
				name:  entry.Name,
				isDir: entry.Mode == filemode.Dir,
			},
		)
	}

	slices.SortFunc(
		result,
		func(left, right ruleDirEntry) int {
			return cmp.Compare(left.name, right.name)
		},
	)

	return result, nil
}

func (source gitTreeRuleSource) readFile(
	ctx context.Context,
	relPath string,
) ([]byte, bool, error) {
	file, err := source.rootTree.File(relPath)
	if errors.Is(err, object.ErrFileNotFound) {
		return nil, false, nil
	}

	if err != nil {
		slog.ErrorContext(ctx, "read Git tree file", "path", relPath, "err", err)

		return nil, false, fmt.Errorf("read tree file %s: %w", relPath, err)
	}

	contents, err := file.Contents()
	if err != nil {
		slog.ErrorContext(ctx, "read Git file contents", "path", relPath, "err", err)

		return nil, false, fmt.Errorf("read tree file contents %s: %w", relPath, err)
	}

	return []byte(contents), true, nil
}

func (source gitTreeRuleSource) moduleDirs(ctx context.Context, target Target) ([]string, error) {
	gitSrc := gitSource{Root: target.Root, Shared: target.Shared}

	dependencies, err := gitSrc.modulePaths(ctx, source.rootTree)
	if err != nil {
		return nil, err
	}

	return dependencies.directories, nil
}

type dependencyRuleEvaluator struct {
	source        ruleSource
	allTargets    []Target
	localCache    map[string]map[string]map[string]bool
	providerCache map[string][]string
}

func resolveDependencyRules(
	ctx context.Context,
	source ruleSource,
	targets []Target,
	rules []dependencyRule,
) ([]Target, error) {
	if len(rules) == 0 {
		return targets, nil
	}

	knownTargets := make(map[string]bool, len(targets))
	for _, entry := range targets {
		knownTargets[entry.Name] = true
	}

	evaluator := &dependencyRuleEvaluator{
		source:        source,
		allTargets:    targets,
		localCache:    map[string]map[string]map[string]bool{},
		providerCache: map[string][]string{},
	}

	resolved := slices.Clone(targets)
	var violations []string

	for index, target := range resolved {
		if target.Enabled == nil || !*target.Enabled {
			continue
		}

		derived, ruleViolations, err := evaluator.deriveForTarget(ctx, target, rules)
		if err != nil {
			return nil, err
		}

		violations = append(violations, ruleViolations...)
		merged, mergeViolations := mergeDerivedDependencies(target, derived, knownTargets)
		violations = append(violations, mergeViolations...)
		resolved[index].DependsOn = merged
	}

	if len(violations) > 0 {
		slog.ErrorContext(
			ctx,
			"workspace dependency rules failed",
			"violations",
			violations,
			"err",
			errDependencyRule,
		)

		return nil, fmt.Errorf("%w:\n%s", errDependencyRule, strings.Join(violations, "\n"))
	}

	if !validDependencyGraph(resolved) {
		slog.ErrorContext(
			ctx,
			"resolved workspace dependency graph contains a cycle",
			"err",
			errDependencyRule,
		)

		return nil, fmt.Errorf("%w: resolved dependency graph contains a cycle", errDependencyRule)
	}

	return resolved, nil
}

func mergeDerivedDependencies(
	target Target,
	derived map[string]string,
	knownTargets map[string]bool,
) ([]string, []string) {
	var violations []string
	mergedSet := make(map[string]bool, len(target.DependsOn)+len(derived))

	for _, manual := range target.DependsOn {
		mergedSet[manual] = true
	}

	for _, dependency := range slices.Sorted(maps.Keys(derived)) {
		sourceLabel := derived[dependency]
		if !knownTargets[dependency] {
			violations = append(
				violations,
				fmt.Sprintf(
					"workspace %s derived unknown dependency %s from %s",
					target.Name,
					dependency,
					sourceLabel,
				),
			)

			continue
		}

		if dependency == target.Name {
			violations = append(
				violations,
				fmt.Sprintf(
					"workspace %s derived self-dependency from %s; add an exclusion or fix the rule",
					target.Name,
					sourceLabel,
				),
			)

			continue
		}

		if slices.Contains(target.DependsOn, dependency) {
			violations = append(
				violations,
				fmt.Sprintf(
					"workspace %s must not list %s in depends_on because it is already derived from %s",
					target.Name,
					dependency,
					sourceLabel,
				),
			)

			continue
		}

		mergedSet[dependency] = true
	}

	merged := slices.Sorted(maps.Keys(mergedSet))
	if merged == nil {
		merged = []string{}
	}

	return merged, violations
}

func recordDerived(derived map[string]string, dependencies []string, sourceLabel string) {
	for _, dependency := range dependencies {
		if _, exists := derived[dependency]; !exists {
			derived[dependency] = sourceLabel
		}
	}
}

func (evaluator *dependencyRuleEvaluator) deriveForTarget(
	ctx context.Context,
	target Target,
	rules []dependencyRule,
) (map[string]string, []string, error) {
	derived := map[string]string{}
	var violations []string

	for _, rule := range rules {
		if !rule.appliesTo(target) {
			continue
		}

		ruleViolations, err := evaluator.evaluateRule(ctx, target, rule, derived)
		if err != nil {
			return nil, nil, err
		}

		violations = append(violations, ruleViolations...)
	}

	return derived, violations, nil
}

func (evaluator *dependencyRuleEvaluator) evaluateRule(
	ctx context.Context,
	target Target,
	rule dependencyRule,
	derived map[string]string,
) ([]string, error) {
	switch rule.Type {
	case dependencyRuleFile:
		return nil, evaluator.evaluateFileRule(ctx, target, rule, derived)
	case dependencyRuleFileGlob:
		return evaluator.evaluateFileGlobRule(ctx, target, rule, derived)
	case dependencyRuleJSONFieldWorkspace:
		return evaluator.evaluateJSONFieldWorkspaceRule(ctx, target, rule, derived)
	case dependencyRuleModuleImport:
		return evaluator.evaluateModuleImportRule(ctx, target, rule, derived)
	case dependencyRuleProvider:
		return nil, evaluator.evaluateProviderRule(ctx, target, rule, derived)
	case dependencyRuleYAMLFieldRequires:
		return evaluator.evaluateYAMLFieldRequiresRule(ctx, target, rule, derived)
	default:
		return nil, errRegistry
	}
}

func (evaluator *dependencyRuleEvaluator) evaluateFileRule(
	ctx context.Context,
	target Target,
	rule dependencyRule,
	derived map[string]string,
) error {
	relPath := path.Join(target.Root, rule.File)

	_, found, err := evaluator.source.readFile(ctx, relPath)
	if err != nil {
		return err
	}

	if found {
		recordDerived(derived, rule.Requires, relPath)
	}

	return nil
}

func (evaluator *dependencyRuleEvaluator) evaluateFileGlobRule(
	ctx context.Context,
	target Target,
	rule dependencyRule,
	derived map[string]string,
) ([]string, error) {
	entries, err := evaluator.source.readDir(ctx, target.Root)
	if err != nil {
		return nil, err
	}

	var violations []string

	for _, entry := range entries {
		if entry.isDir {
			continue
		}

		matched, err := path.Match(rule.Glob, entry.name)
		if err != nil {
			slog.ErrorContext(ctx, "match workspace file glob", "glob", rule.Glob, "err", err)

			return nil, fmt.Errorf("match glob %s: %w", rule.Glob, err)
		}

		if !matched {
			continue
		}

		relPath := path.Join(target.Root, entry.name)
		expected := strings.TrimSuffix(entry.name, rule.StripSuffix)
		if expected == "" {
			violations = append(
				violations,
				fmt.Sprintf(
					"workspace %s manifest %s produced an empty dependency name",
					target.Name,
					relPath,
				),
			)

			continue
		}

		recordDerived(derived, []string{expected}, relPath)
	}

	return violations, nil
}

func (evaluator *dependencyRuleEvaluator) evaluateJSONFieldWorkspaceRule(
	ctx context.Context,
	target Target,
	rule dependencyRule,
	derived map[string]string,
) ([]string, error) {
	relPath := path.Join(target.Root, rule.File)

	data, found, err := evaluator.source.readFile(ctx, relPath)
	if err != nil || !found {
		return nil, err
	}

	fieldValue, ok := readJSONStringField(data, rule.Field)
	if !ok {
		return []string{
			fmt.Sprintf("%s is missing a non-empty string %q field", relPath, rule.Field),
		}, nil
	}

	matchedWorkspace, matched, err := evaluator.resolveWorkspaceByField(ctx, rule, fieldValue)
	if err != nil {
		return nil, err
	}

	if !matched {
		return []string{
			fmt.Sprintf(
				"could not resolve unique workspace under %s for %s %q in %s",
				rule.TargetRootPrefix,
				rule.Field,
				fieldValue,
				relPath,
			),
		}, nil
	}

	recordDerived(derived, []string{matchedWorkspace}, relPath)

	return nil, nil
}

func (evaluator *dependencyRuleEvaluator) evaluateModuleImportRule(
	ctx context.Context,
	target Target,
	rule dependencyRule,
	derived map[string]string,
) ([]string, error) {
	rawDirs, err := evaluator.source.moduleDirs(ctx, target)
	if err != nil {
		return nil, err
	}

	dirs := slices.Clone(rawDirs)
	slices.Sort(dirs)

	var violations []string

	for _, dir := range dirs {
		if dir == target.Root {
			continue
		}

		if required, ok := rule.Modules[dir]; ok {
			recordDerived(derived, required, "module import "+dir)

			continue
		}

		if rule.RequireMapped && strings.HasPrefix(dir, rule.ModulePrefix) {
			violations = append(
				violations,
				fmt.Sprintf(
					"workspace %s imports unmapped module %s; map it in dependency_rules",
					target.Name,
					dir,
				),
			)
		}
	}

	return violations, nil
}

func (evaluator *dependencyRuleEvaluator) evaluateProviderRule(
	ctx context.Context,
	target Target,
	rule dependencyRule,
	derived map[string]string,
) error {
	sources, err := evaluator.loadRequiredProviders(ctx, target.Root)
	if err != nil {
		return err
	}

	for _, providerSource := range sources {
		if required, ok := rule.Providers[providerSource]; ok {
			recordDerived(derived, required, "provider "+providerSource)
		}
	}

	return nil
}

func readJSONStringField(data []byte, field string) (string, bool) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return "", false
	}

	rawValue, ok := object[field]
	if !ok {
		return "", false
	}

	var value string
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return "", false
	}

	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", false
	}

	return trimmed, true
}

func (evaluator *dependencyRuleEvaluator) resolveWorkspaceByField(
	ctx context.Context,
	rule dependencyRule,
	fieldValue string,
) (string, bool, error) {
	var matches []string
	expectedRoot := strings.TrimSuffix(rule.TargetRootPrefix+fieldValue, repoPathSeparator)

	for _, candidate := range evaluator.allTargets {
		if !strings.HasPrefix(candidate.Root, rule.TargetRootPrefix) {
			continue
		}

		matched, err := evaluator.candidateMatchesField(
			ctx,
			candidate,
			rule,
			expectedRoot,
			fieldValue,
		)
		if err != nil {
			return "", false, err
		}

		if matched {
			matches = append(matches, candidate.Name)
		}
	}

	if len(matches) != uniqueWorkspaceMatchCount {
		return "", false, nil
	}

	return matches[0], true, nil
}

func (evaluator *dependencyRuleEvaluator) candidateMatchesField(
	ctx context.Context,
	candidate Target,
	rule dependencyRule,
	expectedRoot string,
	fieldValue string,
) (bool, error) {
	if rule.HCLLocalAttribute != "" {
		localValues, err := evaluator.loadHCLLocals(ctx, candidate.Root)
		if err != nil {
			return false, err
		}

		if localValues[rule.HCLLocalAttribute][fieldValue] {
			return true, nil
		}
	}

	return candidate.Root == expectedRoot ||
		strings.HasPrefix(candidate.Root, expectedRoot+repoPathSeparator), nil
}

func (evaluator *dependencyRuleEvaluator) loadHCLLocals(
	ctx context.Context,
	root string,
) (map[string]map[string]bool, error) {
	if cached, ok := evaluator.localCache[root]; ok {
		return cached, nil
	}

	entries, err := evaluator.source.readDir(ctx, root)
	if err != nil {
		return nil, err
	}

	values := map[string]map[string]bool{}

	for _, entry := range entries {
		if entry.isDir || !isParseableOpenTofuConfig(entry.name) {
			continue
		}

		relPath := path.Join(root, entry.name)
		contents, found, err := evaluator.source.readFile(ctx, relPath)
		if err != nil {
			return nil, err
		}

		if !found {
			continue
		}

		if err := collectHCLLocalStrings(ctx, relPath, contents, values); err != nil {
			return nil, err
		}
	}

	evaluator.localCache[root] = values

	return values, nil
}

func (evaluator *dependencyRuleEvaluator) loadRequiredProviders(
	ctx context.Context,
	root string,
) ([]string, error) {
	if cached, ok := evaluator.providerCache[root]; ok {
		return cached, nil
	}

	entries, err := evaluator.source.readDir(ctx, root)
	if err != nil {
		return nil, err
	}

	foundSet := map[string]bool{}

	for _, entry := range entries {
		if entry.isDir || !isParseableOpenTofuConfig(entry.name) {
			continue
		}

		relPath := path.Join(root, entry.name)
		contents, found, err := evaluator.source.readFile(ctx, relPath)
		if err != nil {
			return nil, err
		}

		if !found {
			continue
		}

		if err := collectRequiredProviderSources(ctx, relPath, contents, foundSet); err != nil {
			return nil, err
		}
	}

	sources := slices.Sorted(maps.Keys(foundSet))
	evaluator.providerCache[root] = sources

	return sources, nil
}

func parseOpenTofuFile(ctx context.Context, name string, contents []byte) (*hcl.File, error) {
	parser := hclparse.NewParser()

	var file *hcl.File
	var diagnostics hcl.Diagnostics
	if strings.HasSuffix(name, jsonExtension) {
		file, diagnostics = parser.ParseJSON(contents, name)
	} else {
		file, diagnostics = parser.ParseHCL(contents, name)
	}

	if diagnostics.HasErrors() {
		slog.ErrorContext(ctx, "parse OpenTofu config", "file", name, "err", diagnostics)

		return nil, fmt.Errorf("parse %s: %w", name, diagnostics)
	}

	return file, nil
}

func collectHCLLocalStrings(
	ctx context.Context,
	name string,
	contents []byte,
	values map[string]map[string]bool,
) error {
	file, err := parseOpenTofuFile(ctx, name, contents)
	if err != nil {
		return err
	}

	content, _, diagnostics := file.Body.PartialContent(&hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: hclLocalsBlockType},
		},
	})
	if diagnostics.HasErrors() {
		slog.ErrorContext(ctx, "read OpenTofu locals blocks", "file", name, "err", diagnostics)

		return fmt.Errorf("read locals in %s: %w", name, diagnostics)
	}

	for _, block := range content.Blocks {
		attrs, attrDiagnostics := block.Body.JustAttributes()
		if attrDiagnostics.HasErrors() {
			slog.ErrorContext(
				ctx,
				"read OpenTofu locals attributes",
				"file",
				name,
				"err",
				attrDiagnostics,
			)

			return fmt.Errorf("read locals attributes in %s: %w", name, attrDiagnostics)
		}

		for attrName, attr := range attrs {
			value, evalDiagnostics := attr.Expr.Value(nil)
			if evalDiagnostics.HasErrors() || value.IsNull() || !value.IsKnown() ||
				!value.Type().Equals(cty.String) {
				continue
			}

			if values[attrName] == nil {
				values[attrName] = map[string]bool{}
			}

			values[attrName][value.AsString()] = true
		}
	}

	return nil
}

func collectRequiredProviderSources(
	ctx context.Context,
	name string,
	contents []byte,
	sources map[string]bool,
) error {
	file, err := parseOpenTofuFile(ctx, name, contents)
	if err != nil {
		return err
	}

	terraformBlocks, _, diagnostics := file.Body.PartialContent(&hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: hclTerraformBlockType},
		},
	})
	if diagnostics.HasErrors() {
		slog.ErrorContext(ctx, "read terraform blocks", "file", name, "err", diagnostics)

		return fmt.Errorf("read terraform blocks in %s: %w", name, diagnostics)
	}

	for _, tfBlock := range terraformBlocks.Blocks {
		if err := collectBlockRequiredProviders(ctx, name, tfBlock.Body, sources); err != nil {
			return err
		}
	}

	return nil
}

func collectBlockRequiredProviders(
	ctx context.Context,
	name string,
	body hcl.Body,
	sources map[string]bool,
) error {
	providerBlocks, _, diagnostics := body.PartialContent(&hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: hclRequiredProvidersBlockType},
		},
	})
	if diagnostics.HasErrors() {
		slog.ErrorContext(ctx, "read required_providers blocks", "file", name, "err", diagnostics)

		return fmt.Errorf("read required_providers in %s: %w", name, diagnostics)
	}

	for _, providerBlock := range providerBlocks.Blocks {
		attrs, attrDiagnostics := providerBlock.Body.JustAttributes()
		if attrDiagnostics.HasErrors() {
			slog.ErrorContext(
				ctx,
				"read required_providers attributes",
				"file",
				name,
				"err",
				attrDiagnostics,
			)

			return fmt.Errorf("read required_providers attributes in %s: %w", name, attrDiagnostics)
		}

		for _, attr := range attrs {
			if source, ok := extractProviderSource(attr.Expr); ok {
				sources[source] = true
			}
		}
	}

	return nil
}

func extractProviderSource(expr hcl.Expression) (string, bool) {
	value, diagnostics := expr.Value(nil)
	if diagnostics.HasErrors() || value.IsNull() || !value.IsKnown() {
		return "", false
	}

	var sourceVal cty.Value

	switch {
	case value.Type().IsObjectType() && value.Type().HasAttribute(hclProviderSourceAttribute):
		sourceVal = value.GetAttr(hclProviderSourceAttribute)
	case value.Type().IsMapType():
		key := cty.StringVal(hclProviderSourceAttribute)
		if !value.HasIndex(key).True() {
			return "", false
		}

		sourceVal = value.Index(key)
	default:
		return "", false
	}

	if sourceVal.IsNull() || !sourceVal.IsKnown() || !sourceVal.Type().Equals(cty.String) {
		return "", false
	}

	normalized := strings.ToLower(strings.TrimSpace(sourceVal.AsString()))
	if normalized == "" {
		return "", false
	}

	return normalized, true
}
