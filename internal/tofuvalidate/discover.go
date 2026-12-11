package tofuvalidate

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

const (
	tfFileExtension = ".tf"
	providerBlock   = "provider"
	dotPrefix       = "."
)

var errNoWorkspaces = errors.New("no OpenTofu workspaces found")

func discoverWorkspaces(rootDir string, excludedDirs []string) ([]string, error) {
	cleanedRoot := filepath.Clean(rootDir)
	excluded := normalizeExcludes(excludedDirs)
	workspaceSet := map[string]bool{}

	err := filepath.WalkDir(
		cleanedRoot,
		func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}

			if entry.IsDir() {
				if shouldSkipDirectory(cleanedRoot, path, entry.Name(), excluded) {
					return filepath.SkipDir
				}

				return nil
			}

			if !strings.HasSuffix(entry.Name(), tfFileExtension) {
				return nil
			}

			hasProvider, err := fileHasTopLevelProvider(path)
			if err != nil {
				return err
			}

			if hasProvider {
				workspaceSet[filepath.Dir(path)] = true
			}

			return nil
		},
	)
	if err != nil {
		slog.Error("discover OpenTofu workspaces", "root", cleanedRoot, "err", err)

		return nil, fmt.Errorf("discover OpenTofu workspaces: %w", err)
	}

	if len(workspaceSet) == 0 {
		return nil, fmt.Errorf("%w: %s", errNoWorkspaces, cleanedRoot)
	}

	workspaces := make([]string, 0, len(workspaceSet))
	for dir := range workspaceSet {
		workspaces = append(workspaces, dir)
	}

	slices.Sort(workspaces)

	return workspaces, nil
}

func normalizeExcludes(excludedDirs []string) []string {
	out := make([]string, 0, len(excludedDirs))
	for _, entry := range excludedDirs {
		trimmed := strings.Trim(strings.TrimSpace(filepath.ToSlash(entry)), sourcePathSeparator)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}

	return out
}

func shouldSkipDirectory(rootDir, path, name string, excluded []string) bool {
	if path == rootDir {
		return false
	}

	if strings.HasPrefix(name, dotPrefix) {
		return true
	}

	rel, err := filepath.Rel(rootDir, path)
	relSlash := ""
	if err == nil {
		relSlash = filepath.ToSlash(rel)
	}

	return slices.Contains(excluded, name) ||
		(relSlash != "" && slices.Contains(excluded, relSlash))
}

func fileHasTopLevelProvider(path string) (bool, error) {
	cleaned := filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(cleaned))
	if err != nil {
		slog.Error("open Terraform directory", "path", cleaned, "err", err)

		return false, fmt.Errorf("open Terraform directory %s: %w", cleaned, err)
	}

	defer func() { _ = root.Close() }()

	content, err := root.ReadFile(filepath.Base(cleaned))
	if err != nil {
		slog.Error("read Terraform file", "path", cleaned, "err", err)

		return false, fmt.Errorf("read Terraform file %s: %w", cleaned, err)
	}

	file, diags := hclsyntax.ParseConfig(content, cleaned, hcl.InitialPos)
	if diags.HasErrors() {
		slog.Error("parse Terraform file", "path", cleaned, "err", diags)

		return false, fmt.Errorf("parse Terraform file %s: %w", cleaned, diags)
	}

	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return false, nil
	}

	for _, block := range body.Blocks {
		if block.Type == providerBlock {
			return true, nil
		}
	}

	return false, nil
}
