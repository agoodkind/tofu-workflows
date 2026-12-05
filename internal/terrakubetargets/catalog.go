// Package terrakubetargets selects targets from a local Configs catalog.
package terrakubetargets

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	strictjson "sigs.k8s.io/json"
)

const (
	catalogVersion     = 1
	workspaceSuffix    = "-deploy"
	namePattern        = "^[a-z0-9]+(-[a-z0-9]+)*$"
	rootPattern        = "^opentofu(/[a-z0-9][a-z0-9_-]*)+$"
	repositoryPattern  = "^[A-Za-z0-9]([A-Za-z0-9-]{0,37}[A-Za-z0-9])?/[A-Za-z0-9_.-]{1,100}$"
	componentSeparator = "/"
	currentDirectory   = "."
	parentDirectory    = ".."
)

var (
	name           = regexp.MustCompile(namePattern)
	root           = regexp.MustCompile(rootPattern)
	repositoryName = regexp.MustCompile(repositoryPattern)
)

// Target identifies a Terrakube workspace and its protected GitHub environment.
type Target struct {
	Name        string `json:"name"`
	Root        string `json:"root"`
	Environment string `json:"environment"`
	Workspace   string `json:"workspace"`
}

type catalog struct {
	Version int           `json:"version"`
	Apps    []application `json:"apps"`
}

type application struct {
	Name        string       `json:"name"`
	Repository  string       `json:"repository"`
	Deployments []deployment `json:"deployments"`
}

type deployment struct {
	Name        string `json:"name"`
	Root        string `json:"root"`
	Environment string `json:"environment"`
	Enabled     *bool  `json:"enabled"`
}

type catalogIndex struct {
	apps         map[string]bool
	repositories map[string]bool
	names        map[string]bool
	environments map[string]bool
	roots        []string
}

type catalogError string

func (issue catalogError) Error() string {
	return string(issue)
}

func selectTargets(data []byte, repository string) ([]Target, error) {
	if repository != "" && !validRepository(repository) {
		return nil, catalogError(
			fmt.Sprintf("repository %q must use the GitHub owner/repo format", repository),
		)
	}

	config, err := unmarshalCatalog(data)
	if err != nil {
		return nil, err
	}

	return config.targets(strings.ToLower(repository))
}

func unmarshalCatalog(data []byte) (catalog, error) {
	var config catalog
	strictErrors, decodeErr := strictjson.UnmarshalStrict(
		data,
		&config,
		strictjson.DisallowDuplicateFields,
	)
	if err := errors.Join(append(strictErrors, decodeErr)...); err != nil {
		slog.Error("Decode deployment catalog", "err", err)

		return catalog{}, fmt.Errorf("decode deployment catalog: %w", err)
	}

	if config.Version != catalogVersion {
		return catalog{}, catalogError(
			fmt.Sprintf("unsupported version %d, expected %d", config.Version, catalogVersion),
		)
	}

	if config.Apps == nil {
		return catalog{}, catalogError("deployment catalog apps must be an array")
	}

	return config, nil
}

func (config catalog) targets(repository string) ([]Target, error) {
	index := catalogIndex{
		apps:         make(map[string]bool),
		repositories: make(map[string]bool),
		names:        make(map[string]bool),
		environments: make(map[string]bool),
	}

	targets := []Target{}

	for _, app := range config.Apps {
		if err := index.addApplication(app); err != nil {
			return nil, err
		}

		selected := repository == "" || strings.EqualFold(app.Repository, repository)
		for _, entry := range app.Deployments {
			if err := index.addDeployment(entry); err != nil {
				return nil, err
			}

			if selected && *entry.Enabled {
				target := Target{
					Name:        entry.Name,
					Root:        entry.Root,
					Environment: entry.Environment,
					Workspace:   entry.Name + workspaceSuffix,
				}
				targets = append(targets, target)
			}
		}
	}

	if repository != "" && !index.repositories[repository] {
		return nil, catalogError(
			fmt.Sprintf("repository %q does not have an app in the deployment catalog", repository),
		)
	}

	return targets, nil
}

func (index *catalogIndex) addApplication(app application) error {
	repository := strings.ToLower(app.Repository)
	switch {
	case !name.MatchString(app.Name):
		return catalogError(fmt.Sprintf("invalid app name %q", app.Name))
	case !validRepository(app.Repository):
		return catalogError(
			fmt.Sprintf(
				"app %q repository %q must use the GitHub owner/repo format",
				app.Name,
				app.Repository,
			),
		)
	case app.Deployments == nil:
		return catalogError(fmt.Sprintf("app %q deployments must be an array", app.Name))
	case index.apps[app.Name]:
		return catalogError(fmt.Sprintf("duplicate app name %q", app.Name))
	case index.repositories[repository]:
		return catalogError(fmt.Sprintf("duplicate app repository %q", app.Repository))
	}

	index.apps[app.Name] = true
	index.repositories[repository] = true

	return nil
}

func (index *catalogIndex) addDeployment(entry deployment) error {
	switch {
	case !name.MatchString(entry.Name):
		return catalogError(fmt.Sprintf("invalid deployment name %q", entry.Name))
	case !root.MatchString(entry.Root):
		return catalogError(
			fmt.Sprintf("deployment %q has invalid root %q", entry.Name, entry.Root),
		)
	case !name.MatchString(entry.Environment):
		return catalogError(
			fmt.Sprintf("deployment %q has invalid environment %q", entry.Name, entry.Environment),
		)
	case entry.Enabled == nil:
		return catalogError(
			fmt.Sprintf("deployment %q requires a boolean enabled value", entry.Name),
		)
	case index.names[entry.Name]:
		return catalogError(fmt.Sprintf("duplicate deployment name %q", entry.Name))
	case index.environments[entry.Environment]:
		return catalogError(fmt.Sprintf("duplicate deployment environment %q", entry.Environment))
	}

	for _, existing := range index.roots {
		if rootsOverlap(entry.Root, existing) {
			return catalogError(
				fmt.Sprintf("deployment roots %q and %q overlap", entry.Root, existing),
			)
		}
	}

	index.names[entry.Name] = true
	index.environments[entry.Environment] = true
	index.roots = append(index.roots, entry.Root)

	return nil
}

func rootsOverlap(left, right string) bool {
	return left == right || strings.HasPrefix(left, right+componentSeparator) ||
		strings.HasPrefix(right, left+componentSeparator)
}

func validRepository(value string) bool {
	_, repo, _ := strings.Cut(value, componentSeparator)

	return repositoryName.MatchString(value) && repo != currentDirectory && repo != parentDirectory
}
