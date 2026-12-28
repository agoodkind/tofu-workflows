package terrakubequeue

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"
)

const (
	hclConfigExtension      = ".tf"
	jsonConfigExtension     = ".tf.json"
	tofuConfigExtension     = ".tofu"
	tofuJSONConfigExtension = ".tofu.json"
	tfvarsExtension         = ".tfvars"
	tfvarsJSONExtension     = ".tfvars.json"
	lockFilename            = ".terraform.lock.hcl"
	jsonExtension           = ".json"
	localModulePrefix       = "./"
	parentModulePrefix      = "../"
	moduleBlockType         = "module"
	moduleLabelName         = "name"
	moduleSourceAttribute   = "source"
)

type moduleDependencies struct {
	directories []string
	inputs      []string
}

func (g gitSource) modulePaths(
	ctx context.Context,
	rootTree *object.Tree,
) (*moduleDependencies, error) {
	visited := map[string]bool{}
	var dependencies moduleDependencies

	pending := []string{g.Root}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[dir] {
			continue
		}

		visited[dir] = true
		dependencies.directories = append(dependencies.directories, dir)
		if err := ctx.Err(); err != nil {
			slog.WarnContext(ctx, "read module cancelled", "directory", dir, "err", err)

			return nil, fmt.Errorf("read module %s: %w", dir, err)
		}

		tree := rootTree
		if dir != repoRootPath {
			var err error
			tree, err = rootTree.Tree(dir)
			if err != nil {
				return nil, fmt.Errorf("read module tree %s: %w", dir, err)
			}
		}

		var parsedFiles []*hcl.File

		for _, entry := range tree.Entries {
			file := entry.Name
			if !isParseableOpenTofuConfig(file) {
				continue
			}

			name := path.Join(dir, file)
			contents, err := trackedContents(tree, file)
			if err != nil {
				return nil, err
			}

			parsed, modules, err := parseModuleFile(name, []byte(contents))
			if err != nil {
				return nil, err
			}

			parsedFiles = append(parsedFiles, parsed)

			localModules, err := resolveLocalModules(ctx, dir, modules)
			if err != nil {
				return nil, err
			}

			pending = append(pending, localModules...)
		}

		dependencies.inputs = append(
			dependencies.inputs,
			moduleFileInputs(parsedFiles, dir, g.Root)...,
		)
	}

	return &dependencies, nil
}

func isParseableOpenTofuConfig(file string) bool {
	return strings.HasSuffix(file, hclConfigExtension) ||
		strings.HasSuffix(file, jsonConfigExtension) ||
		strings.HasSuffix(file, tofuConfigExtension) ||
		strings.HasSuffix(file, tofuJSONConfigExtension)
}

func isOpenTofuConfigFile(file string) bool {
	base := path.Base(file)

	return base == lockFilename ||
		isParseableOpenTofuConfig(base) ||
		strings.HasSuffix(base, tfvarsExtension) ||
		strings.HasSuffix(base, tfvarsJSONExtension)
}

func resolveLocalModules(ctx context.Context, dir string, modules []string) ([]string, error) {
	var pending []string

	for _, module := range modules {
		if !strings.HasPrefix(module, localModulePrefix) &&
			!strings.HasPrefix(module, parentModulePrefix) {
			continue
		}

		resolved := path.Join(dir, module)
		if strings.HasPrefix(resolved, parentModulePrefix) {
			slog.ErrorContext(
				ctx,
				"module resolves outside the repository",
				"module",
				module,
				"err",
				reconcile.ErrQueue,
			)

			return nil, fmt.Errorf(
				"%w: module %s resolves outside the deployment repository",
				reconcile.ErrQueue,
				module,
			)
		}

		pending = append(pending, resolved)
	}

	return pending, nil
}

func parseModuleFile(name string, contents []byte) (*hcl.File, []string, error) {
	parser := hclparse.NewParser()
	var file *hcl.File
	var diagnostics hcl.Diagnostics
	if strings.HasSuffix(name, jsonExtension) {
		file, diagnostics = parser.ParseJSON(contents, name)
	} else {
		file, diagnostics = parser.ParseHCL(contents, name)
	}

	if diagnostics.HasErrors() {
		slog.Error("read module configuration", "file", name, "err", diagnostics)

		return nil, nil, fmt.Errorf("parse %s: %w", name, diagnostics)
	}

	blocks, _, diagnostics := file.Body.PartialContent(&hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: moduleBlockType, LabelNames: []string{moduleLabelName}},
		},
	})
	if diagnostics.HasErrors() {
		return nil, nil, fmt.Errorf("read modules in %s: %w", name, diagnostics)
	}

	var sources []string

	for _, block := range blocks.Blocks {
		attrs, _, diag := block.Body.PartialContent(&hcl.BodySchema{
			Attributes: []hcl.AttributeSchema{{Name: moduleSourceAttribute, Required: true}},
		})
		if diag.HasErrors() {
			return nil, nil, fmt.Errorf("read module source in %s: %w", name, diag)
		}

		value, diag := attrs.Attributes[moduleSourceAttribute].Expr.Value(nil)
		if diag.HasErrors() || value.IsNull() || !value.Type().Equals(cty.String) {
			return nil, nil, fmt.Errorf(
				"%w: module source in %s must be a literal string",
				reconcile.ErrQueue,
				name,
			)
		}

		sources = append(sources, value.AsString())
	}

	return file, sources, nil
}
