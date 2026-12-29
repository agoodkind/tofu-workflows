package terrakubequeue

import (
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

const (
	singleTraversalLength        = 1
	pathTraversalLength          = 2
	filesetArgCount              = 2
	formatVerbStep               = 2
	formatPercentByte            = '%'
	formatStringVerb             = 's'
	localsBlockType              = "locals"
	formatFunctionName           = "format"
	fileFunctionName             = "file"
	templateFileFunctionName     = "templatefile"
	fileExistsFunctionName       = "fileexists"
	fileSetFunctionName          = "fileset"
	fileBase64FunctionName       = "filebase64"
	fileMD5FunctionName          = "filemd5"
	fileSHA1FunctionName         = "filesha1"
	fileSHA256FunctionName       = "filesha256"
	fileSHA512FunctionName       = "filesha512"
	fileBase64SHA256FunctionName = "filebase64sha256"
	fileBase64SHA512FunctionName = "filebase64sha512"
	pathObjectName               = "path"
	localObjectName              = "local"
	eachObjectName               = "each"
	pathModuleField              = "module"
	pathRootField                = "root"
	pathWorkingDirectoryField    = "cwd"
)

var errWideFileInput = errors.New("workspace file inputs widen to a shared ancestor directory")

func wideningAncestorInputs(root string, inputs, shared []string) []string {
	cleanRoot := path.Clean(root)
	seen := map[string]bool{}
	var widened []string

	for _, input := range inputs {
		if input == "" || isGlobInput(input) {
			continue
		}

		cleaned := path.Clean(input)
		if cleaned == cleanRoot || seen[cleaned] {
			continue
		}

		isStrictAncestor := cleaned == repoRootPath ||
			strings.HasPrefix(cleanRoot, cleaned+repoPathSeparator)
		if !isStrictAncestor || slices.Contains(shared, cleaned) {
			continue
		}

		seen[cleaned] = true
		widened = append(widened, cleaned)
	}

	slices.Sort(widened)

	return widened
}

type evaluatedString struct {
	value      string
	pathRooted bool
}

type moduleEvaluator struct {
	dir    string
	root   string
	locals map[string]hclsyntax.Expression
}

type resolvedFileset struct {
	base string
	glob string
}

type localUsage struct {
	resolvedFileset bool
	safeFileArg     bool
	other           bool
	usedByLocals    map[string]bool
}

type filesetAnalysis struct {
	evaluator        moduleEvaluator
	localAttrs       map[*hclsyntax.Attribute]string
	resolvedFilesets map[*hclsyntax.FunctionCallExpr]resolvedFileset
	fallbackFilesets map[*hclsyntax.FunctionCallExpr]string
	filesetLocalBase map[string]string
	filesetInputs    []string
	localUsages      map[string]*localUsage
	suppressedLocals map[string]bool
}

// moduleFileInputs tracks files and globs a module directory references across
// all of its configuration files, including files outside its directory.
func moduleFileInputs(files []*hcl.File, dir, root string) []string {
	bodies := make([]*hclsyntax.Body, 0, len(files))
	for _, file := range files {
		body, ok := file.Body.(*hclsyntax.Body)
		if !ok {
			// JSON expressions can reference files from any object. Count every
			// path in the repository as a possible dependency.
			return []string{repoRootPath}
		}

		bodies = append(bodies, body)
	}

	locals, localAttrs := collectModuleLocals(bodies)
	analysis := analyzeModuleFilesets(
		bodies,
		moduleEvaluator{dir: dir, root: root, locals: locals},
		localAttrs,
	)

	return collectModuleInputs(bodies, analysis)
}

func collectModuleLocals(
	bodies []*hclsyntax.Body,
) (map[string]hclsyntax.Expression, map[*hclsyntax.Attribute]string) {
	locals := map[string]hclsyntax.Expression{}
	localAttrs := map[*hclsyntax.Attribute]string{}

	for _, body := range bodies {
		for _, block := range body.Blocks {
			if block.Type != localsBlockType || len(block.Labels) != 0 {
				continue
			}

			for name, attr := range block.Body.Attributes {
				locals[name] = attr.Expr
				localAttrs[attr] = name
			}
		}
	}

	return locals, localAttrs
}

func analyzeModuleFilesets(
	bodies []*hclsyntax.Body,
	evaluator moduleEvaluator,
	localAttrs map[*hclsyntax.Attribute]string,
) *filesetAnalysis {
	analysis := &filesetAnalysis{
		evaluator:        evaluator,
		localAttrs:       localAttrs,
		resolvedFilesets: map[*hclsyntax.FunctionCallExpr]resolvedFileset{},
		fallbackFilesets: map[*hclsyntax.FunctionCallExpr]string{},
		filesetLocalBase: map[string]string{},
		filesetInputs:    nil,
		localUsages:      map[string]*localUsage{},
		suppressedLocals: nil,
	}

	walker := &filesetAnalyzerWalker{
		analysis: analysis,
		stack:    nil,
	}

	for _, body := range bodies {
		_ = hclsyntax.Walk(body, walker)
	}

	analysis.suppressedLocals = computeSuppressedLocals(analysis.localUsages)

	return analysis
}

type filesetAnalyzerWalker struct {
	analysis *filesetAnalysis
	stack    []hclsyntax.Node
}

func (w *filesetAnalyzerWalker) Enter(node hclsyntax.Node) hcl.Diagnostics {
	w.stack = append(w.stack, node)

	switch expr := node.(type) {
	case *hclsyntax.FunctionCallExpr:
		if expr.Name == fileSetFunctionName {
			w.recordFilesetCall(expr)
		}
	case *hclsyntax.ScopeTraversalExpr:
		w.recordLocalUsage(expr)
	}

	return nil
}

func (w *filesetAnalyzerWalker) Exit(_ hclsyntax.Node) hcl.Diagnostics {
	w.stack = w.stack[:len(w.stack)-1]

	return nil
}

func (w *filesetAnalyzerWalker) recordFilesetCall(call *hclsyntax.FunctionCallExpr) {
	if len(call.Args) == 0 {
		return
	}

	basePath, baseOK := w.analysis.evaluator.evalPath(call.Args[0])
	if !baseOK {
		w.analysis.filesetInputs = append(w.analysis.filesetInputs, w.analysis.evaluator.dir)
		if w.analysis.evaluator.root != w.analysis.evaluator.dir {
			w.analysis.filesetInputs = append(w.analysis.filesetInputs, w.analysis.evaluator.root)
		}

		return
	}

	if len(call.Args) >= filesetArgCount {
		pattern, patOK := w.analysis.evaluator.evalString(call.Args[1], map[string]bool{})
		if patOK && validGlobPattern(pattern.value) {
			glob := path.Join(basePath, pattern.value)
			w.analysis.resolvedFilesets[call] = resolvedFileset{base: basePath, glob: glob}
			w.analysis.filesetInputs = append(w.analysis.filesetInputs, glob)

			if localName, ok := w.directLocalAssignment(call); ok {
				w.analysis.filesetLocalBase[localName] = basePath
			}

			return
		}
	}

	w.analysis.fallbackFilesets[call] = basePath
	w.analysis.filesetInputs = append(w.analysis.filesetInputs, basePath)
}

func (w *filesetAnalyzerWalker) directLocalAssignment(expr hclsyntax.Expression) (string, bool) {
	if len(w.stack) < pathTraversalLength {
		return "", false
	}

	attr, ok := w.stack[len(w.stack)-pathTraversalLength].(*hclsyntax.Attribute)
	if !ok || attr.Expr != expr {
		return "", false
	}

	name, exists := w.analysis.localAttrs[attr]

	return name, exists
}

func (w *filesetAnalyzerWalker) recordLocalUsage(expr *hclsyntax.ScopeTraversalExpr) {
	name, ok := localTraversalName(expr)
	if !ok {
		return
	}

	usage := w.analysis.usageFor(name)
	if call, inFirstArg := enclosingFirstArgCall(w.stack); inFirstArg {
		w.recordFirstArgUsage(usage, call)

		return
	}

	if parentLocal, ok := enclosingLocalAttr(w.stack, w.analysis.localAttrs); ok {
		usage.usedByLocals[parentLocal] = true

		return
	}

	usage.other = true
}

func (w *filesetAnalyzerWalker) recordFirstArgUsage(
	usage *localUsage,
	call *hclsyntax.FunctionCallExpr,
) {
	if call.Name == fileSetFunctionName {
		if _, resolved := w.analysis.resolvedFilesets[call]; resolved {
			usage.resolvedFileset = true
		} else {
			usage.other = true
		}

		return
	}

	if isSafeFilesetFileArg(call.Args[0], w.analysis.evaluator) {
		usage.safeFileArg = true
	} else {
		usage.other = true
	}
}

func (a *filesetAnalysis) usageFor(name string) *localUsage {
	usage, ok := a.localUsages[name]
	if !ok {
		usage = &localUsage{
			resolvedFileset: false,
			safeFileArg:     false,
			other:           false,
			usedByLocals:    map[string]bool{},
		}
		a.localUsages[name] = usage
	}

	return usage
}

func computeSuppressedLocals(usages map[string]*localUsage) map[string]bool {
	reaches := map[string]bool{}

	for name, usage := range usages {
		if usage.resolvedFileset {
			reaches[name] = true
		}
	}

	propagateFilesetReachability(usages, reaches)

	suppressed := map[string]bool{}

	for name, usage := range usages {
		if !usage.other && reaches[name] {
			suppressed[name] = true
		}
	}

	pruneEscapingLocals(usages, suppressed)

	return suppressed
}

func propagateFilesetReachability(usages map[string]*localUsage, reaches map[string]bool) {
	changed := true
	for changed {
		changed = false

		for name, usage := range usages {
			if reaches[name] {
				continue
			}

			for parent := range usage.usedByLocals {
				if reaches[parent] {
					reaches[name] = true
					changed = true

					break
				}
			}
		}
	}
}

func pruneEscapingLocals(usages map[string]*localUsage, suppressed map[string]bool) {
	changed := true
	for changed {
		changed = false

		for name := range suppressed {
			for parent := range usages[name].usedByLocals {
				if !suppressed[parent] {
					delete(suppressed, name)
					changed = true

					break
				}
			}
		}
	}
}

func collectModuleInputs(bodies []*hclsyntax.Body, analysis *filesetAnalysis) []string {
	collector := &inputCollectorWalker{
		analysis: analysis,
		stack:    nil,
		seen:     map[string]bool{},
		inputs:   nil,
	}

	for _, input := range analysis.filesetInputs {
		collector.add(input)
	}

	for _, body := range bodies {
		_ = hclsyntax.Walk(body, collector)
	}

	slices.Sort(collector.inputs)

	return collector.inputs
}

type inputCollectorWalker struct {
	analysis *filesetAnalysis
	stack    []hclsyntax.Node
	seen     map[string]bool
	inputs   []string
}

func (w *inputCollectorWalker) Enter(node hclsyntax.Node) hcl.Diagnostics {
	w.stack = append(w.stack, node)

	switch expr := node.(type) {
	case *hclsyntax.TemplateExpr:
		w.visitTemplateExpr(expr)
	case *hclsyntax.FunctionCallExpr:
		w.visitFunctionCallExpr(expr)
	}

	return nil
}

func (w *inputCollectorWalker) Exit(_ hclsyntax.Node) hcl.Diagnostics {
	w.stack = w.stack[:len(w.stack)-1]

	return nil
}

func (w *inputCollectorWalker) add(input string) {
	if input == "" || w.seen[input] {
		return
	}

	w.seen[input] = true
	w.inputs = append(w.inputs, input)
}

func (w *inputCollectorWalker) visitTemplateExpr(expr *hclsyntax.TemplateExpr) {
	if w.isSuppressedTemplate(expr) {
		return
	}

	if input, ok := w.analysis.evaluator.templatePath(expr); ok {
		w.add(input)
	}
}

func (w *inputCollectorWalker) visitFunctionCallExpr(expr *hclsyntax.FunctionCallExpr) {
	if expr.Name == formatFunctionName {
		w.visitFormatCall(expr)

		return
	}

	if expr.Name == fileSetFunctionName || !fileFunction(expr.Name) || len(expr.Args) == 0 {
		return
	}

	if input, ok := w.analysis.evaluator.evalPath(expr.Args[0]); ok {
		w.add(input)

		return
	}

	if w.resolvedDynamicFileArg(expr.Args[0]) {
		return
	}

	w.add(w.analysis.evaluator.dir)
	if w.analysis.evaluator.root != w.analysis.evaluator.dir {
		w.add(w.analysis.evaluator.root)
	}
}

func (w *inputCollectorWalker) visitFormatCall(expr *hclsyntax.FunctionCallExpr) {
	if w.isSuppressedFormat(expr) {
		return
	}

	if input, ok := w.analysis.evaluator.formatPathPrefix(expr); ok {
		w.add(input)
	}
}

func (w *inputCollectorWalker) resolvedDynamicFileArg(expr hclsyntax.Expression) bool {
	for {
		switch typed := expr.(type) {
		case *hclsyntax.ParenthesesExpr:
			expr = typed.Expression
		case *hclsyntax.TemplateWrapExpr:
			expr = typed.Wrapped
		case *hclsyntax.TemplateExpr:
			if w.isFilesetElementTemplate(typed) {
				return true
			}

			_, ok := w.analysis.evaluator.templatePath(typed)

			return ok
		case *hclsyntax.FunctionCallExpr:
			if typed.Name != formatFunctionName {
				return false
			}

			if w.isFilesetElementFormat(typed) {
				return true
			}

			_, ok := w.analysis.evaluator.formatPathPrefix(typed)

			return ok
		default:
			return false
		}
	}
}

func (w *inputCollectorWalker) isSuppressedTemplate(expr *hclsyntax.TemplateExpr) bool {
	if parentLocal, ok := enclosingLocalAttr(w.stack, w.analysis.localAttrs); ok &&
		w.analysis.suppressedLocals[parentLocal] {
		return true
	}

	if call, inFirstArg := enclosingFirstArgCall(w.stack); inFirstArg {
		if _, resolved := w.analysis.resolvedFilesets[call]; resolved {
			return true
		}

		if fileFunction(call.Name) && w.isFilesetElementTemplate(expr) {
			return true
		}
	}

	return false
}

func (w *inputCollectorWalker) isSuppressedFormat(expr *hclsyntax.FunctionCallExpr) bool {
	if parentLocal, ok := enclosingLocalAttr(w.stack, w.analysis.localAttrs); ok &&
		w.analysis.suppressedLocals[parentLocal] {
		return true
	}

	if call, inFirstArg := enclosingFirstArgCall(w.stack); inFirstArg {
		if _, resolved := w.analysis.resolvedFilesets[call]; resolved {
			return true
		}

		if fileFunction(call.Name) && w.isFilesetElementFormat(expr) {
			return true
		}
	}

	return false
}

func (w *inputCollectorWalker) isFilesetElementTemplate(expr *hclsyntax.TemplateExpr) bool {
	prefix, varName, found := w.analysis.evaluator.templateDynamicIdentifier(expr)
	if !found {
		return false
	}

	return w.isFilesetLoopVar(prefix, varName)
}

func (w *inputCollectorWalker) isFilesetElementFormat(expr *hclsyntax.FunctionCallExpr) bool {
	prefix, varName, found := w.analysis.evaluator.formatDynamicIdentifier(expr)
	if !found {
		return false
	}

	return w.isFilesetLoopVar(prefix, varName)
}

func (w *inputCollectorWalker) isFilesetLoopVar(prefix, varName string) bool {
	for _, node := range slices.Backward(w.stack) {
		forExpr, isFor := node.(*hclsyntax.ForExpr)
		if !isFor {
			continue
		}

		if forExpr.ValVar != varName && forExpr.KeyVar != varName {
			continue
		}

		base, hasBase := w.analysis.filesetBaseForExpr(forExpr.CollExpr)
		if hasBase && base == prefix {
			return true
		}
	}

	return false
}

func (a *filesetAnalysis) filesetBaseForExpr(expr hclsyntax.Expression) (string, bool) {
	switch typed := expr.(type) {
	case *hclsyntax.ParenthesesExpr:
		return a.filesetBaseForExpr(typed.Expression)
	case *hclsyntax.TemplateWrapExpr:
		return a.filesetBaseForExpr(typed.Wrapped)
	case *hclsyntax.FunctionCallExpr:
		if resolved, exists := a.resolvedFilesets[typed]; exists {
			return resolved.base, true
		}

		if len(typed.Args) == singleTraversalLength && isFilesetCollectionWrapper(typed.Name) {
			return a.filesetBaseForExpr(typed.Args[0])
		}
	}

	if localName, ok := localTraversalName(expr); ok {
		base, exists := a.filesetLocalBase[localName]

		return base, exists
	}

	return "", false
}

func isFilesetCollectionWrapper(name string) bool {
	return slices.Contains(
		[]string{"compact", "distinct", "reverse", "sort", "tolist", "toset"},
		name,
	)
}

func enclosingFirstArgCall(stack []hclsyntax.Node) (*hclsyntax.FunctionCallExpr, bool) {
	for idx := len(stack) - pathTraversalLength; idx >= 0; idx-- {
		call, ok := stack[idx].(*hclsyntax.FunctionCallExpr)
		if !ok || !fileFunction(call.Name) || len(call.Args) == 0 {
			continue
		}

		if stack[idx+1] == call.Args[0] {
			return call, true
		}
	}

	return nil, false
}

func enclosingLocalAttr(
	stack []hclsyntax.Node,
	localAttrs map[*hclsyntax.Attribute]string,
) (string, bool) {
	for _, node := range slices.Backward(stack) {
		attr, ok := node.(*hclsyntax.Attribute)
		if !ok {
			continue
		}

		if name, exists := localAttrs[attr]; exists {
			return name, true
		}
	}

	return "", false
}

func isSafeFilesetFileArg(expr hclsyntax.Expression, evaluator moduleEvaluator) bool {
	if _, ok := evaluator.evalPath(expr); ok {
		return true
	}

	switch typed := expr.(type) {
	case *hclsyntax.ParenthesesExpr:
		return isSafeFilesetFileArg(typed.Expression, evaluator)
	case *hclsyntax.TemplateWrapExpr:
		return isSafeFilesetFileArg(typed.Wrapped, evaluator)
	case *hclsyntax.TemplateExpr:
	case *hclsyntax.FunctionCallExpr:
		if typed.Name != formatFunctionName {
			return false
		}
	default:
		return false
	}

	safe := true
	_ = hclsyntax.VisitAll(
		expr,
		func(node hclsyntax.Node) hcl.Diagnostics {
			traversalExpr, ok := node.(*hclsyntax.ScopeTraversalExpr)
			if !ok {
				return nil
			}

			if !isSafeFilesetTraversal(traversalExpr, evaluator) {
				safe = false
			}

			return nil
		},
	)

	return safe
}

func isSafeFilesetTraversal(
	expr *hclsyntax.ScopeTraversalExpr,
	evaluator moduleEvaluator,
) bool {
	traversal, diag := hcl.AbsTraversalForExpr(expr)
	if diag.HasErrors() || len(traversal) == 0 {
		return false
	}

	if len(traversal) == singleTraversalLength {
		return true
	}

	switch traversal.RootName() {
	case pathObjectName, eachObjectName:
		return true
	case localObjectName:
		_, ok := evaluator.evalString(expr, map[string]bool{})

		return ok
	default:
		return false
	}
}

func (e moduleEvaluator) evalPath(expr hclsyntax.Expression) (string, bool) {
	evaluated, ok := e.evalString(expr, map[string]bool{})
	if !ok {
		return "", false
	}

	if evaluated.pathRooted {
		return path.Clean(evaluated.value), true
	}

	return path.Join(e.root, evaluated.value), true
}

func (e moduleEvaluator) evalString(
	expr hclsyntax.Expression,
	visiting map[string]bool,
) (evaluatedString, bool) {
	switch typed := expr.(type) {
	case *hclsyntax.ParenthesesExpr:
		return e.evalString(typed.Expression, visiting)
	case *hclsyntax.TemplateWrapExpr:
		return e.evalString(typed.Wrapped, visiting)
	case *hclsyntax.LiteralValueExpr:
		if typed.Val.Type().Equals(cty.String) && !typed.Val.IsNull() && typed.Val.IsKnown() {
			return evaluatedString{value: typed.Val.AsString(), pathRooted: false}, true
		}
	case *hclsyntax.ScopeTraversalExpr:
		return e.evalScopeTraversal(typed, visiting)
	case *hclsyntax.TemplateExpr:
		return e.evalTemplateString(typed, visiting)
	case *hclsyntax.FunctionCallExpr:
		if typed.Name == formatFunctionName {
			return e.evalFormatCall(typed, visiting)
		}
	}

	return evaluatedString{value: "", pathRooted: false}, false
}

func (e moduleEvaluator) evalScopeTraversal(
	expr *hclsyntax.ScopeTraversalExpr,
	visiting map[string]bool,
) (evaluatedString, bool) {
	if base, ok := e.pathTraversalBase(expr); ok {
		return evaluatedString{value: base, pathRooted: true}, true
	}

	name, ok := localTraversalName(expr)
	if !ok || visiting[name] {
		return evaluatedString{value: "", pathRooted: false}, false
	}

	localExpr, exists := e.locals[name]
	if !exists {
		return evaluatedString{value: "", pathRooted: false}, false
	}

	visiting[name] = true
	defer delete(visiting, name)

	return e.evalString(localExpr, visiting)
}

func (e moduleEvaluator) evalTemplateString(
	expr *hclsyntax.TemplateExpr,
	visiting map[string]bool,
) (evaluatedString, bool) {
	var builder strings.Builder
	pathRooted := false

	for _, part := range expr.Parts {
		evaluated, ok := e.evalString(part, visiting)
		if !ok {
			return evaluatedString{value: "", pathRooted: false}, false
		}

		if builder.Len() == 0 && evaluated.pathRooted {
			pathRooted = true
		}

		builder.WriteString(evaluated.value)
	}

	return evaluatedString{value: builder.String(), pathRooted: pathRooted}, true
}

func (e moduleEvaluator) evalFormatCall(
	call *hclsyntax.FunctionCallExpr,
	visiting map[string]bool,
) (evaluatedString, bool) {
	if len(call.Args) == 0 {
		return evaluatedString{value: "", pathRooted: false}, false
	}

	spec, ok := e.evalString(call.Args[0], visiting)
	if !ok {
		return evaluatedString{value: "", pathRooted: false}, false
	}

	args := make([]evaluatedString, 0, len(call.Args)-1)
	for _, argExpr := range call.Args[1:] {
		argVal, argOK := e.evalString(argExpr, visiting)
		if !argOK {
			return evaluatedString{value: "", pathRooted: false}, false
		}

		args = append(args, argVal)
	}

	return evalFormatString(spec.value, args)
}

func evalFormatString(spec string, args []evaluatedString) (evaluatedString, bool) {
	var builder strings.Builder
	pathRooted := false
	argIdx := 0

	for idx := 0; idx < len(spec); {
		if spec[idx] != formatPercentByte {
			builder.WriteByte(spec[idx])
			idx++

			continue
		}

		if idx+1 >= len(spec) {
			return evaluatedString{value: "", pathRooted: false}, false
		}

		switch spec[idx+1] {
		case formatPercentByte:
			builder.WriteByte(formatPercentByte)
		case formatStringVerb:
			if argIdx >= len(args) {
				return evaluatedString{value: "", pathRooted: false}, false
			}

			if builder.Len() == 0 && args[argIdx].pathRooted {
				pathRooted = true
			}

			builder.WriteString(args[argIdx].value)
			argIdx++
		default:
			return evaluatedString{value: "", pathRooted: false}, false
		}

		idx += formatVerbStep
	}

	if argIdx != len(args) {
		return evaluatedString{value: "", pathRooted: false}, false
	}

	return evaluatedString{value: builder.String(), pathRooted: pathRooted}, true
}

func (e moduleEvaluator) formatPathPrefix(call *hclsyntax.FunctionCallExpr) (string, bool) {
	if call.Name != formatFunctionName || len(call.Args) < pathTraversalLength {
		return "", false
	}

	spec, ok := e.evalString(call.Args[0], map[string]bool{})
	if !ok {
		return "", false
	}

	return evalFormatPrefix(spec.value, call.Args[1:], e)
}

func evalFormatPrefix(
	spec string,
	argExprs []hclsyntax.Expression,
	evaluator moduleEvaluator,
) (string, bool) {
	var builder strings.Builder
	pathRooted := false
	argIdx := 0

	for idx := 0; idx < len(spec); {
		if spec[idx] != formatPercentByte {
			builder.WriteByte(spec[idx])
			idx++

			continue
		}

		if idx+1 >= len(spec) {
			return "", false
		}

		switch spec[idx+1] {
		case formatPercentByte:
			builder.WriteByte(formatPercentByte)
		case formatStringVerb:
			if argIdx >= len(argExprs) {
				return "", false
			}

			argVal, argOK := evaluator.evalString(argExprs[argIdx], map[string]bool{})
			if !argOK {
				return prefixDirectory(builder.String(), pathRooted)
			}

			if builder.Len() == 0 && argVal.pathRooted {
				pathRooted = true
			}

			builder.WriteString(argVal.value)
			argIdx++
		default:
			return "", false
		}

		idx += formatVerbStep
	}

	if argIdx != len(argExprs) || !pathRooted {
		return "", false
	}

	return path.Clean(builder.String()), true
}

func prefixDirectory(prefix string, pathRooted bool) (string, bool) {
	if !pathRooted || prefix == "" {
		return "", false
	}

	if !strings.HasSuffix(prefix, repoPathSeparator) {
		prefix = path.Dir(prefix)
	}

	return path.Clean(prefix), true
}

func (e moduleEvaluator) formatDynamicIdentifier(
	call *hclsyntax.FunctionCallExpr,
) (string, string, bool) {
	if call.Name != formatFunctionName || len(call.Args) < pathTraversalLength {
		return "", "", false
	}

	spec, ok := e.evalString(call.Args[0], map[string]bool{})
	if !ok {
		return "", "", false
	}

	formatSpec := spec.value
	var builder strings.Builder
	pathRooted := false
	argExprs := call.Args[1:]
	argIdx := 0

	for idx := 0; idx < len(formatSpec); {
		if formatSpec[idx] != formatPercentByte {
			builder.WriteByte(formatSpec[idx])
			idx++

			continue
		}

		if idx+1 >= len(formatSpec) {
			return "", "", false
		}

		switch formatSpec[idx+1] {
		case formatPercentByte:
			builder.WriteByte(formatPercentByte)
		case formatStringVerb:
			if argIdx >= len(argExprs) {
				return "", "", false
			}

			argVal, argOK := e.evalString(argExprs[argIdx], map[string]bool{})
			if !argOK {
				prefix := builder.String()
				if !pathRooted ||
					!strings.HasSuffix(prefix, repoPathSeparator) ||
					argIdx != len(argExprs)-1 ||
					idx+formatVerbStep != len(formatSpec) {
					return "", "", false
				}

				varName, isIdent := singleIdentifierName(argExprs[argIdx])
				if !isIdent {
					return "", "", false
				}

				return path.Clean(prefix), varName, true
			}

			if builder.Len() == 0 && argVal.pathRooted {
				pathRooted = true
			}

			builder.WriteString(argVal.value)
			argIdx++
		default:
			return "", "", false
		}

		idx += formatVerbStep
	}

	return "", "", false
}

func (e moduleEvaluator) templatePath(expr *hclsyntax.TemplateExpr) (string, bool) {
	if len(expr.Parts) < pathTraversalLength {
		return "", false
	}

	base, ok := e.pathTraversalBase(expr.Parts[0])
	if !ok {
		return "", false
	}

	var suffix strings.Builder

	for _, part := range expr.Parts[1:] {
		evaluated, resolved := e.evalString(part, map[string]bool{})
		if !resolved {
			prefix := suffix.String()
			if !strings.HasSuffix(prefix, repoPathSeparator) {
				prefix = path.Dir(prefix)
			}

			return path.Join(base, prefix), true
		}

		suffix.WriteString(evaluated.value)
	}

	return path.Join(base, suffix.String()), true
}

func (e moduleEvaluator) templateDynamicIdentifier(
	expr *hclsyntax.TemplateExpr,
) (string, string, bool) {
	if len(expr.Parts) < pathTraversalLength {
		return "", "", false
	}

	base, ok := e.pathTraversalBase(expr.Parts[0])
	if !ok {
		return "", "", false
	}

	var suffix strings.Builder

	for idx, part := range expr.Parts[1:] {
		evaluated, resolved := e.evalString(part, map[string]bool{})
		if !resolved {
			prefix := suffix.String()
			if !strings.HasSuffix(prefix, repoPathSeparator) ||
				idx != len(expr.Parts)-pathTraversalLength {
				return "", "", false
			}

			varName, isIdent := singleIdentifierName(part)
			if !isIdent {
				return "", "", false
			}

			return path.Join(base, prefix), varName, true
		}

		suffix.WriteString(evaluated.value)
	}

	return "", "", false
}

func (e moduleEvaluator) pathTraversalBase(expr hclsyntax.Expression) (string, bool) {
	traversal, diag := hcl.AbsTraversalForExpr(expr)
	if diag.HasErrors() || len(traversal) != pathTraversalLength ||
		traversal.RootName() != pathObjectName {
		return "", false
	}

	field, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return "", false
	}

	switch field.Name {
	case pathModuleField:
		return e.dir, true
	case pathRootField, pathWorkingDirectoryField:
		return e.root, true
	default:
		return "", false
	}
}

func localTraversalName(expr hclsyntax.Expression) (string, bool) {
	traversal, diag := hcl.AbsTraversalForExpr(expr)
	if diag.HasErrors() || len(traversal) != pathTraversalLength ||
		traversal.RootName() != localObjectName {
		return "", false
	}

	field, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return "", false
	}

	return field.Name, true
}

func singleIdentifierName(expr hclsyntax.Expression) (string, bool) {
	traversal, diag := hcl.AbsTraversalForExpr(expr)
	if diag.HasErrors() || len(traversal) != singleTraversalLength {
		return "", false
	}

	return traversal.RootName(), true
}

func fileFunction(name string) bool {
	return slices.Contains(
		[]string{
			fileFunctionName,
			templateFileFunctionName,
			fileExistsFunctionName,
			fileSetFunctionName,
			fileBase64FunctionName,
			fileMD5FunctionName,
			fileSHA1FunctionName,
			fileSHA256FunctionName,
			fileSHA512FunctionName,
			fileBase64SHA256FunctionName,
			fileBase64SHA512FunctionName,
		},
		name,
	)
}
