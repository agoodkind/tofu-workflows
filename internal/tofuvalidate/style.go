package tofuvalidate

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

const (
	tftestExtension    = ".tftest.hcl"
	tofutestExtension  = ".tofutest.hcl"
	wiringFilename     = "wiring.tf"
	importsFilename    = "imports.tf"
	movedFilename      = "moved.tf"
	removedFilename    = "removed.tf"
	moduleBlock        = "module"
	resourceBlock      = "resource"
	lifecycleBlock     = "lifecycle"
	preventDestroyAttr = "prevent_destroy"
	mergeFunctionName  = "merge"
	headerCommentStart = "# "
	headerCommentEnd   = "."
	nameStatusColumns  = 2
)

var (
	errStyleViolations = errors.New("OpenTofu style violations found")
	errInvalidGitRoot  = errors.New("directory is outside git repository")
	errMissingBaseRef  = errors.New("git base ref is missing from local checkout")

	defaultStyleExcludes = []string{"modules", "hosts", "sites"}
	identIndexPattern    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hunkHeaderPattern    = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

	disallowedBlocks = map[string]bool{
		"run":           true,
		"assert":        true,
		"check":         true,
		"validation":    true,
		"precondition":  true,
		"postcondition": true,
	}

	wiringAllowedBlocks = map[string]bool{
		"module": true,
		"locals": true,
		"output": true,
	}

	wiringSkippedModuleAttrs = map[string]bool{
		"source":  true,
		"version": true,
	}

	stateBlockFilenames = map[string]string{
		"import":  importsFilename,
		"moved":   movedFilename,
		"removed": removedFilename,
	}

	stateFiles = map[string]bool{
		importsFilename: true,
		movedFilename:   true,
		removedFilename: true,
	}
)

// StyleOptions configures declarative OpenTofu style checking.
type StyleOptions struct {
	Directory string
	Exclude   []string
	BaseRef   string
	Stdout    io.Writer
}

type styleFinding struct {
	relPath string
	line    int
	column  int
	message string
}

type fileScope struct {
	absPath      string
	relPath      string
	allLines     bool
	changedLines map[int]bool
}

// CheckStyle validates OpenTofu files under StyleOptions.Directory against
// declarative style rules.
//
// When StyleOptions.BaseRef is non-empty, only files and lines added or
// modified relative to BaseRef are checked. When StyleOptions.BaseRef is empty,
// every OpenTofu file under StyleOptions.Directory is checked in full.
//
// Example: check changed OpenTofu files against origin/main.
//
//	err := tofuvalidate.CheckStyle(ctx, tofuvalidate.StyleOptions{
//		Directory: "./opentofu",
//		Exclude:   []string{"modules", "hosts", "sites"},
//		BaseRef:   "origin/main",
//		Stdout:    os.Stdout,
//	})
//	fmt.Println(err) // <nil> when no style violations exist
func CheckStyle(ctx context.Context, opts StyleOptions) error {
	rootDir, err := resolveRootDirectory(opts.Directory)
	if err != nil {
		return err
	}

	excludes := normalizeStyleExcludes(opts.Exclude)

	var scopes []fileScope
	if baseRef := strings.TrimSpace(opts.BaseRef); baseRef != "" {
		scopes, err = collectGitScopedFiles(ctx, rootDir, baseRef)
	} else {
		scopes, err = collectAllScopedFiles(rootDir)
	}

	if err != nil {
		return err
	}

	var findings []styleFinding

	for _, scope := range scopes {
		fileFindings, err := checkScopedFile(scope, excludes)
		if err != nil {
			return err
		}

		findings = append(findings, fileFindings...)
	}

	return reportStyleFindings(ctx, opts.Stdout, findings)
}

func normalizeStyleExcludes(raw []string) []string {
	normalized := normalizeExcludes(raw)
	if len(normalized) == 0 {
		return append([]string(nil), defaultStyleExcludes...)
	}

	return normalized
}

func reportStyleFindings(
	ctx context.Context,
	out io.Writer,
	findings []styleFinding,
) error {
	if len(findings) == 0 {
		return nil
	}

	slices.SortFunc(findings, compareFindings)

	stdout := out
	if stdout == nil {
		stdout = io.Discard
	}

	for _, finding := range findings {
		if _, err := fmt.Fprintf(
			stdout,
			"%s:%d:%d: %s\n",
			finding.relPath,
			finding.line,
			finding.column,
			finding.message,
		); err != nil {
			slog.ErrorContext(ctx, "write style finding", "err", err)

			return fmt.Errorf("write style finding: %w", err)
		}
	}

	return errStyleViolations
}

func compareFindings(left, right styleFinding) int {
	if c := cmp.Compare(left.relPath, right.relPath); c != 0 {
		return c
	}

	if c := cmp.Compare(left.line, right.line); c != 0 {
		return c
	}

	if c := cmp.Compare(left.column, right.column); c != 0 {
		return c
	}

	return cmp.Compare(left.message, right.message)
}

func collectAllScopedFiles(rootDir string) ([]fileScope, error) {
	cleanedRoot := filepath.Clean(rootDir)
	var scopes []fileScope

	err := filepath.WalkDir(
		cleanedRoot,
		func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}

			if entry.IsDir() {
				if path != cleanedRoot && strings.HasPrefix(entry.Name(), dotPrefix) {
					return filepath.SkipDir
				}

				return nil
			}

			if !isStyleTargetFile(entry.Name()) {
				return nil
			}

			rel, err := filepath.Rel(cleanedRoot, path)
			if err != nil {
				slog.Error("resolve relative path", "path", path, "err", err)

				return fmt.Errorf("resolve relative path for %s: %w", path, err)
			}

			scopes = append(
				scopes,
				fileScope{
					absPath:  path,
					relPath:  filepath.ToSlash(rel),
					allLines: true,
				},
			)

			return nil
		},
	)
	if err != nil {
		slog.Error("walk OpenTofu directory", "root", cleanedRoot, "err", err)

		return nil, fmt.Errorf("walk OpenTofu directory %s: %w", cleanedRoot, err)
	}

	slices.SortFunc(
		scopes,
		func(a, b fileScope) int {
			return cmp.Compare(a.relPath, b.relPath)
		},
	)

	return scopes, nil
}

func collectGitScopedFiles(
	ctx context.Context,
	rootDir string,
	baseRef string,
) ([]fileScope, error) {
	repoRoot, err := gitTopLevel(ctx, rootDir)
	if err != nil {
		return nil, err
	}

	evalRepoRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		slog.ErrorContext(ctx, "resolve git repository root", "root", repoRoot, "err", err)

		return nil, fmt.Errorf("resolve git repository root %s: %w", repoRoot, err)
	}

	evalRootDir, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		slog.ErrorContext(ctx, "resolve workspace directory", "dir", rootDir, "err", err)

		return nil, fmt.Errorf("resolve workspace directory %s: %w", rootDir, err)
	}

	relRootDir, err := filepath.Rel(evalRepoRoot, evalRootDir)
	if err != nil || isParentRelative(relRootDir) {
		slog.ErrorContext(
			ctx,
			"workspace directory outside git repository",
			"dir",
			rootDir,
			"err",
			errInvalidGitRoot,
		)

		return nil, fmt.Errorf("%w: %s", errInvalidGitRoot, rootDir)
	}

	if err := verifyGitBaseRef(ctx, evalRepoRoot, baseRef); err != nil {
		return nil, err
	}

	diffRange := baseRef + "...HEAD"
	diffOut, err := runGit(
		ctx,
		evalRepoRoot,
		"-c",
		"core.quotepath=false",
		"diff",
		"--unified=0",
		"--diff-filter=AM",
		diffRange,
		"--",
		relRootDir,
	)
	if err != nil {
		return nil, err
	}

	addedOut, err := runGit(
		ctx,
		evalRepoRoot,
		"-c",
		"core.quotepath=false",
		"diff",
		"--name-status",
		"--diff-filter=A",
		diffRange,
		"--",
		relRootDir,
	)
	if err != nil {
		return nil, err
	}

	changedByFile, err := parseUnifiedDiff(diffOut)
	if err != nil {
		return nil, err
	}

	addedFiles := parseAddedFiles(addedOut)

	return buildGitFileScopes(evalRepoRoot, evalRootDir, changedByFile, addedFiles), nil
}

func buildGitFileScopes(
	evalRepoRoot string,
	evalRootDir string,
	changedByFile map[string]map[int]bool,
	addedFiles map[string]bool,
) []fileScope {
	allPaths := map[string]bool{}

	for path := range changedByFile {
		allPaths[path] = true
	}

	for path := range addedFiles {
		allPaths[path] = true
	}

	scopes := make([]fileScope, 0, len(allPaths))
	for gitPath := range allPaths {
		scope, included := buildSingleGitScope(
			evalRepoRoot,
			evalRootDir,
			gitPath,
			changedByFile[gitPath],
			addedFiles[gitPath],
		)
		if included {
			scopes = append(scopes, scope)
		}
	}

	slices.SortFunc(
		scopes,
		func(a, b fileScope) int {
			return cmp.Compare(a.relPath, b.relPath)
		},
	)

	return scopes
}

func buildSingleGitScope(
	evalRepoRoot string,
	evalRootDir string,
	gitPath string,
	changedLines map[int]bool,
	isNew bool,
) (fileScope, bool) {
	absPath := filepath.Join(evalRepoRoot, filepath.FromSlash(gitPath))
	rel, err := filepath.Rel(evalRootDir, absPath)
	if err != nil || isParentRelative(rel) {
		return fileScope{}, false
	}

	relSlash := filepath.ToSlash(rel)
	if !isStyleTargetFile(filepath.Base(relSlash)) || hasDotDirSegment(relSlash) {
		return fileScope{}, false
	}

	if !isNew && len(changedLines) == 0 {
		return fileScope{}, false
	}

	return fileScope{
		absPath:      absPath,
		relPath:      relSlash,
		allLines:     isNew,
		changedLines: changedLines,
	}, true
}

func gitTopLevel(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(out), nil
}

func verifyGitBaseRef(ctx context.Context, repoRoot, baseRef string) error {
	if _, err := runGit(
		ctx,
		repoRoot,
		"rev-parse",
		"--verify",
		"--quiet",
		baseRef+"^{commit}",
	); err != nil {
		slog.ErrorContext(ctx, "resolve style base ref", "base_ref", baseRef, "err", err)

		return fmt.Errorf(
			"%w %q (configure actions/checkout with fetch-depth: 0 or pass a fetched --base-ref): %w",
			errMissingBaseRef,
			baseRef,
			err,
		)
	}

	return nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		slog.ErrorContext(ctx, "git command failed", "args", fullArgs, "err", err)

		return "", fmt.Errorf(
			"run git %s: %w: %s",
			strings.Join(fullArgs, " "),
			err,
			strings.TrimSpace(stderr.String()),
		)
	}

	return stdout.String(), nil
}

func parseUnifiedDiff(diffText string) (map[string]map[int]bool, error) {
	changed := map[string]map[int]bool{}
	currentFile := ""

	for line := range strings.SplitSeq(diffText, "\n") {
		if path, found := strings.CutPrefix(line, "+++ b/"); found {
			currentFile = path

			continue
		}

		if strings.HasPrefix(line, "+++ /dev/null") {
			currentFile = ""

			continue
		}

		if currentFile == "" || !strings.HasPrefix(line, "@@ ") {
			continue
		}

		if err := recordHunkLines(changed, currentFile, line); err != nil {
			return nil, err
		}
	}

	return changed, nil
}

func recordHunkLines(
	changed map[string]map[int]bool,
	filePath string,
	hunkLine string,
) error {
	match := hunkHeaderPattern.FindStringSubmatch(hunkLine)
	if match == nil {
		return nil
	}

	start, err := strconv.Atoi(match[1])
	if err != nil {
		slog.Error("parse diff hunk start", "hunk", hunkLine, "err", err)

		return fmt.Errorf("parse diff hunk start %q: %w", hunkLine, err)
	}

	count := 1
	if match[2] != "" {
		count, err = strconv.Atoi(match[2])
		if err != nil {
			slog.Error("parse diff hunk count", "hunk", hunkLine, "err", err)

			return fmt.Errorf("parse diff hunk count %q: %w", hunkLine, err)
		}
	}

	if count == 0 {
		return nil
	}

	lines := changed[filePath]
	if lines == nil {
		lines = map[int]bool{}
		changed[filePath] = lines
	}

	for lineNum := start; lineNum < start+count; lineNum++ {
		lines[lineNum] = true
	}

	return nil
}

func parseAddedFiles(nameStatusText string) map[string]bool {
	added := map[string]bool{}

	for line := range strings.SplitSeq(nameStatusText, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		parts := strings.SplitN(trimmed, "\t", nameStatusColumns)
		if len(parts) == nameStatusColumns && strings.HasPrefix(parts[0], "A") {
			added[parts[1]] = true
		}
	}

	return added
}

func isParentRelative(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isStyleTargetFile(name string) bool {
	return strings.HasSuffix(name, tfFileExtension) ||
		strings.HasSuffix(name, tftestExtension) ||
		strings.HasSuffix(name, tofutestExtension)
}

func hasDotDirSegment(relSlash string) bool {
	dir := filepath.ToSlash(filepath.Dir(relSlash))
	if dir == "." {
		return false
	}

	for segment := range strings.SplitSeq(dir, "/") {
		if strings.HasPrefix(segment, dotPrefix) {
			return true
		}
	}

	return false
}

func checkScopedFile(scope fileScope, excludes []string) ([]styleFinding, error) {
	baseName := filepath.Base(scope.relPath)
	if strings.HasSuffix(baseName, tftestExtension) ||
		strings.HasSuffix(baseName, tofutestExtension) {
		return []styleFinding{
			{
				relPath: scope.relPath,
				line:    1,
				column:  1,
				message: "omit OpenTofu test files",
			},
		}, nil
	}

	content, err := readFileViaOpenRoot(scope.absPath)
	if err != nil {
		return nil, err
	}

	checker := &fileChecker{
		scope:               scope,
		baseName:            baseName,
		isWiring:            baseName == wiringFilename,
		isStateFile:         stateFiles[baseName],
		isRootWorkspaceFile: isRootWorkspacePath(scope.relPath, excludes),
	}

	if scope.allLines || scope.changedLines[1] {
		checker.checkHeaderComment(content)
	}

	file, diags := hclsyntax.ParseConfig(content, scope.absPath, hcl.InitialPos)
	if diags.HasErrors() {
		slog.Error("parse Terraform file", "path", scope.absPath, "err", diags)

		return nil, fmt.Errorf("parse Terraform file %s: %w", scope.absPath, diags)
	}

	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return checker.findings, nil
	}

	checker.checkTopLevelBody(body)

	return checker.findings, nil
}

func readFileViaOpenRoot(path string) ([]byte, error) {
	cleaned := filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(cleaned))
	if err != nil {
		slog.Error("open Terraform directory", "path", cleaned, "err", err)

		return nil, fmt.Errorf("open Terraform directory %s: %w", cleaned, err)
	}

	defer func() { _ = root.Close() }()

	content, err := root.ReadFile(filepath.Base(cleaned))
	if err != nil {
		slog.Error("read Terraform file", "path", cleaned, "err", err)

		return nil, fmt.Errorf("read Terraform file %s: %w", cleaned, err)
	}

	return content, nil
}

func isRootWorkspacePath(relSlash string, excludes []string) bool {
	firstSegment, _, _ := strings.Cut(relSlash, "/")

	return !slices.Contains(excludes, firstSegment)
}

type fileChecker struct {
	scope               fileScope
	baseName            string
	isWiring            bool
	isStateFile         bool
	isRootWorkspaceFile bool
	findings            []styleFinding
}

func (c *fileChecker) addFinding(rng hcl.Range, message string) {
	c.findings = append(
		c.findings,
		styleFinding{
			relPath: c.scope.relPath,
			line:    rng.Start.Line,
			column:  rng.Start.Column,
			message: message,
		},
	)
}

func (c *fileChecker) inScope(r hcl.Range) bool {
	if c.scope.allLines {
		return true
	}

	for line := r.Start.Line; line <= r.End.Line; line++ {
		if c.scope.changedLines[line] {
			return true
		}
	}

	return false
}

func (c *fileChecker) checkHeaderComment(content []byte) {
	firstLine, _, _ := strings.Cut(string(content), "\n")
	firstLine = strings.TrimRight(firstLine, "\r")

	if !strings.HasPrefix(firstLine, headerCommentStart) ||
		!strings.HasSuffix(firstLine, headerCommentEnd) {
		c.findings = append(
			c.findings,
			styleFinding{
				relPath: c.scope.relPath,
				line:    1,
				column:  1,
				message: "start file with a single-sentence header comment beginning with '# ' and ending with '.'",
			},
		)

		return
	}

	commentText := strings.TrimPrefix(firstLine, headerCommentStart)
	for token := range strings.FieldsSeq(commentText) {
		word := strings.TrimFunc(token, isWordTrimRune)
		if word == "the" || word == "The" {
			c.findings = append(
				c.findings,
				styleFinding{
					relPath: c.scope.relPath,
					line:    1,
					column:  1,
					message: "omit definite articles ('the' or 'The') in the file header comment",
				},
			)

			return
		}
	}
}

func isWordTrimRune(r rune) bool {
	return unicode.IsPunct(r) || unicode.IsSymbol(r)
}

func (c *fileChecker) checkTopLevelBody(body *hclsyntax.Body) {
	for _, block := range body.Blocks {
		c.checkTopLevelBlockPlacement(block)
		c.checkBlock(block)
	}

	for _, attr := range body.Attributes {
		c.checkExpr(attr.Expr, c.isWiring)
	}
}

func (c *fileChecker) checkTopLevelBlockPlacement(block *hclsyntax.Block) {
	if !c.inScope(block.Range()) {
		return
	}

	if c.isWiring && !wiringAllowedBlocks[block.Type] {
		c.addFinding(block.TypeRange, "wiring.tf allows only module, locals, and output blocks")
	}

	if c.isStateFile && block.Type == resourceBlock {
		c.addFinding(block.TypeRange, "omit resource blocks in state transition files")
	}

	if block.Type == moduleBlock && !c.isWiring {
		c.addFinding(block.TypeRange, "define module blocks in wiring.tf")
	}

	if requiredFile, ok := stateBlockFilenames[block.Type]; ok && c.baseName != requiredFile {
		c.addFinding(
			block.TypeRange,
			fmt.Sprintf("define %s blocks in %s", block.Type, requiredFile),
		)
	}
}

func (c *fileChecker) checkBlock(block *hclsyntax.Block) {
	if disallowedBlocks[block.Type] && c.inScope(block.Range()) {
		c.addFinding(block.TypeRange, fmt.Sprintf("omit %s blocks", block.Type))
	}

	for _, attr := range block.Body.Attributes {
		if block.Type == lifecycleBlock &&
			attr.Name == preventDestroyAttr &&
			c.inScope(attr.Range()) {
			c.addFinding(attr.NameRange, "omit lifecycle prevent_destroy")
		}

		checkLiterals := c.isWiring &&
			(block.Type != moduleBlock || !wiringSkippedModuleAttrs[attr.Name])
		c.checkExpr(attr.Expr, checkLiterals)
	}

	for _, child := range block.Body.Blocks {
		c.checkBlock(child)
	}
}

func (c *fileChecker) checkExpr(expr hclsyntax.Expression, checkWiringLiterals bool) {
	walker := &exprWalker{
		checker:             c,
		checkWiringLiterals: checkWiringLiterals,
	}
	_ = hclsyntax.Walk(expr, walker)
}

type exprWalker struct {
	checker             *fileChecker
	checkWiringLiterals bool
	parents             []hclsyntax.Node
}

func (w *exprWalker) Enter(node hclsyntax.Node) hcl.Diagnostics {
	var parent hclsyntax.Node
	if len(w.parents) > 0 {
		parent = w.parents[len(w.parents)-1]
	}

	w.parents = append(w.parents, node)

	w.inspectNode(node, parent)

	return nil
}

func (w *exprWalker) Exit(_ hclsyntax.Node) hcl.Diagnostics {
	if len(w.parents) > 0 {
		w.parents = w.parents[:len(w.parents)-1]
	}

	return nil
}

func (w *exprWalker) inspectNode(node hclsyntax.Node, parent hclsyntax.Node) {
	switch expr := node.(type) {
	case *hclsyntax.ConditionalExpr:
		if w.checker.inScope(expr.Range()) {
			w.checker.addFinding(expr.Range(), "omit ternary conditional expressions")
		}
	case *hclsyntax.LiteralValueExpr:
		if w.checkWiringLiterals &&
			w.checker.inScope(expr.Range()) &&
			!isAllowedWiringLiteral(expr, parent) {
			w.checker.addFinding(expr.Range(), "omit literal values in wiring.tf")
		}
	case *hclsyntax.IndexExpr:
		w.checker.checkIndexExpr(expr)
	case *hclsyntax.ScopeTraversalExpr:
		w.checker.checkTraversal(expr.Traversal)
	case *hclsyntax.RelativeTraversalExpr:
		w.checker.checkTraversal(expr.Traversal)
	case *hclsyntax.ForExpr:
		w.checker.checkForExpr(expr)
	case *hclsyntax.FunctionCallExpr:
		w.checker.checkFunctionCallExpr(expr)
	}
}

func isAllowedWiringLiteral(lit *hclsyntax.LiteralValueExpr, parent hclsyntax.Node) bool {
	if lit.Val.IsNull() {
		binOp, ok := parent.(*hclsyntax.BinaryOpExpr)

		return ok && (binOp.Op == hclsyntax.OpEqual || binOp.Op == hclsyntax.OpNotEqual)
	}

	if lit.Val.IsKnown() && lit.Val.Type() == cty.String && lit.Val.AsString() == "" {
		_, ok := parent.(*hclsyntax.TemplateExpr)

		return ok
	}

	return false
}

func (c *fileChecker) checkIndexExpr(expr *hclsyntax.IndexExpr) {
	if c.isStateFile || !c.inScope(expr.Range()) {
		return
	}

	if c.isRootWorkspaceFile {
		c.addFinding(expr.Range(), "omit index subscripts in root workspace files")

		return
	}

	if isNumericLiteralExpr(expr.Key) {
		c.addFinding(expr.Range(), "omit numeric literal index subscripts")

		return
	}

	if isIdentStringLiteralExpr(expr.Key) {
		c.addFinding(
			expr.Range(),
			"use attribute access instead of string literal index subscripts",
		)
	}
}

func (c *fileChecker) checkTraversal(traversal hcl.Traversal) {
	if c.isStateFile {
		return
	}

	for _, step := range traversal {
		indexStep, ok := step.(hcl.TraverseIndex)
		if !ok || !c.inScope(indexStep.SrcRange) {
			continue
		}

		c.checkTraverseIndex(indexStep)
	}
}

func (c *fileChecker) checkTraverseIndex(step hcl.TraverseIndex) {
	if c.isRootWorkspaceFile {
		c.addFinding(step.SrcRange, "omit index subscripts in root workspace files")

		return
	}

	if !step.Key.IsKnown() || step.Key.IsNull() {
		return
	}

	if step.Key.Type() == cty.Number {
		c.addFinding(step.SrcRange, "omit numeric literal index subscripts")

		return
	}

	if step.Key.Type() == cty.String && identIndexPattern.MatchString(step.Key.AsString()) {
		c.addFinding(
			step.SrcRange,
			"use attribute access instead of string literal index subscripts",
		)
	}
}

func (c *fileChecker) checkForExpr(expr *hclsyntax.ForExpr) {
	if c.isStateFile || c.isWiring {
		return
	}

	if c.inScope(expr.Range()) {
		c.addFinding(expr.Range(), "omit inline for expressions outside wiring.tf")
	}
}

func (c *fileChecker) checkFunctionCallExpr(expr *hclsyntax.FunctionCallExpr) {
	if c.isStateFile || c.isWiring || expr.Name != mergeFunctionName {
		return
	}

	if c.inScope(expr.Range()) {
		c.addFinding(expr.Range(), "omit merge calls outside wiring.tf")
	}
}

func isNumericLiteralExpr(expr hclsyntax.Expression) bool {
	lit, ok := expr.(*hclsyntax.LiteralValueExpr)

	return ok && lit.Val.IsKnown() && !lit.Val.IsNull() && lit.Val.Type() == cty.Number
}

func isIdentStringLiteralExpr(expr hclsyntax.Expression) bool {
	if lit, ok := expr.(*hclsyntax.LiteralValueExpr); ok {
		return isIdentStringVal(lit.Val)
	}

	tmpl, isTmpl := expr.(*hclsyntax.TemplateExpr)
	if !isTmpl || len(tmpl.Parts) != 1 {
		return false
	}

	lit, isLit := tmpl.Parts[0].(*hclsyntax.LiteralValueExpr)

	return isLit && isIdentStringVal(lit.Val)
}

func isIdentStringVal(val cty.Value) bool {
	return val.IsKnown() &&
		!val.IsNull() &&
		val.Type() == cty.String &&
		identIndexPattern.MatchString(val.AsString())
}
