// Deployment enrollment limits each executor run to an enabled workspace.

package terrakubeexec

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
)

const (
	enrollmentFile                = ".github/terrakube/enrollments.json"
	enrollmentVersion             = 1
	workspaceRootPrefix           = "opentofu/"
	deploymentWorkspaceSuffix     = "-deploy"
	workspaceSelectorExpression   = "^[a-z0-9][a-z0-9_-]*(/[a-z0-9][a-z0-9_-]*)+$"
	deploymentWorkspaceExpression = "^[a-z0-9]+(-[a-z0-9]+)*-deploy$"
	enrollmentNameExpression      = "^[a-z0-9]+(-[a-z0-9]+)*$"
)

var (
	workspaceSelector    = regexp.MustCompile(workspaceSelectorExpression)
	deploymentWorkspace  = regexp.MustCompile(deploymentWorkspaceExpression)
	enrollmentName       = regexp.MustCompile(enrollmentNameExpression)
	errEnrollmentVersion = errors.New("unsupported Configs enrollment version")
	errEnrollmentTarget  = errors.New("verified Configs enrollment does not match this deployment")
)

type enrolledDeployment struct {
	Name               string `json:"name"`
	Root               string `json:"root"`
	Enabled            bool   `json:"enabled"`
	PromotionBranch    string `json:"promotion_branch"`
	PostApplyHealthURL string `json:"post_apply_health_url"`
}

type enrollment struct {
	Version int `json:"version"`
	Apps    []struct {
		Name        string               `json:"name"`
		Deployments []enrolledDeployment `json:"deployments"`
	} `json:"apps"`
}

type deploymentIdentity struct {
	service            string
	deployment         string
	postApplyHealthURL *url.URL
}

func requireEnrollment(
	readFile trackedFileReader,
	selected deployment,
) (deploymentIdentity, error) {
	raw, err := readFile(enrollmentFile)
	if err != nil {
		return deploymentIdentity{}, err
	}

	var catalog enrollment
	if err := json.Unmarshal([]byte(raw), &catalog); err != nil {
		return deploymentIdentity{}, executionError("decode verified Configs enrollment", err)
	}

	if catalog.Version != enrollmentVersion {
		return deploymentIdentity{}, errEnrollmentVersion
	}

	var identity deploymentIdentity

	for _, app := range catalog.Apps {
		for _, target := range app.Deployments {
			if target.Root != workspaceRootPrefix+selected.selector {
				continue
			}

			if identity.service != "" || !target.Enabled || !enrollmentName.MatchString(app.Name) ||
				target.Name+deploymentWorkspaceSuffix != selected.workspace ||
				target.PromotionBranch != selected.branch {
				return deploymentIdentity{}, errEnrollmentTarget
			}

			healthURL, err := parseHealthURL(target.PostApplyHealthURL)
			if err != nil {
				return deploymentIdentity{}, err
			}

			identity = deploymentIdentity{
				service:            app.Name,
				deployment:         target.Name,
				postApplyHealthURL: healthURL,
			}
		}
	}

	if identity.service == "" {
		return deploymentIdentity{}, errEnrollmentTarget
	}

	return identity, nil
}
