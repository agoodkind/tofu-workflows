package terrakubeexec

import (
	"strings"
	"testing"
)

const (
	testEnrollmentCatalog = `{
		"version":1,
		"apps":[{
			"name":"catalog",
			"repository":"example-fixture-owner/catalog",
			"deployments":[{
				"name":"catalog-qa",
				"root":"opentofu/host-a/catalog-qa",
				"promotion_branch":"terrakube/catalog-qa",
				"environment":"terrakube-catalog-qa",
				"enabled":true,
				"shared_inputs":[]
			}]
		}]
	}`

	testEnrollmentQAWorkspace   = "catalog-qa-deploy"
	testEnrollmentProdWorkspace = "catalog-prod-deploy"
	testEnrollmentQABranch      = "terrakube/catalog-qa"
	testEnrollmentProdBranch    = "terrakube/catalog-prod"
	testEnrollmentSelector      = "host-a/catalog-qa"
	testEnrollmentService       = "catalog"
	testEnrollmentDeployment    = "catalog-qa"
	testEnrollmentEnabled       = `"enabled":true`
	testEnrollmentDisabled      = `"enabled":false`
	testEnrollmentFilename      = ".github/terrakube/enrollments.json"
)

func TestEnrollmentSelectsADeploymentFromTheVerifiedCommit(t *testing.T) {
	for _, test := range []struct {
		name      string
		workspace string
		branch    string
		catalog   string
		wantError bool
	}{
		{
			name:      "enrolled workspace",
			workspace: testEnrollmentQAWorkspace,
			branch:    testEnrollmentQABranch,
			catalog:   testEnrollmentCatalog,
		},
		{
			name:      "different workspace",
			workspace: testEnrollmentProdWorkspace,
			branch:    testEnrollmentQABranch,
			catalog:   testEnrollmentCatalog,
			wantError: true,
		},
		{
			name:      "different promotion branch",
			workspace: testEnrollmentQAWorkspace,
			branch:    testEnrollmentProdBranch,
			catalog:   testEnrollmentCatalog,
			wantError: true,
		},
		{
			name:      "disabled deployment",
			workspace: testEnrollmentQAWorkspace,
			branch:    testEnrollmentQABranch,
			catalog: strings.Replace(
				testEnrollmentCatalog,
				testEnrollmentEnabled,
				testEnrollmentDisabled,
				1,
			),
			wantError: true,
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				readFile := func(path string) (string, error) {
					if path != testEnrollmentFilename {
						t.Fatalf("read %s, want verified enrollment file", path)
					}

					return test.catalog, nil
				}
				selected := deployment{
					selector:  testEnrollmentSelector,
					workspace: test.workspace,
					branch:    test.branch,
				}
				identity, err := requireEnrollment(readFile, selected)
				if (err != nil) != test.wantError {
					t.Fatalf(
						"requireEnrollment returned %v, expected error = %v",
						err,
						test.wantError,
					)
				}

				expected := deploymentIdentity{
					service:    testEnrollmentService,
					deployment: testEnrollmentDeployment,
				}
				if !test.wantError && identity != expected {
					t.Fatalf("deployment identity = %+v; want %+v", identity, expected)
				}
			},
		)
	}
}
