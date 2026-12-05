package terrakubeexec

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
)

const (
	testEnrollmentCommit  = "1234567890123456789012345678901234567890"
	testEnrollmentCatalog = `{
		"version":1,
		"apps":[{
			"name":"search",
			"repository":"agoodkind/search",
			"deployments":[{
				"name":"search-qa",
				"root":"opentofu/suburban/search-qa",
				"promotion_branch":"terrakube/search-qa",
				"environment":"terrakube-search-qa",
				"enabled":true,
				"shared_inputs":[]
			}]
		}]
	}`

	testEnrollmentQAWorkspace     = "search-qa-deploy"
	testEnrollmentProdWorkspace   = "search-prod-deploy"
	testEnrollmentQABranch        = "terrakube/search-qa"
	testEnrollmentProdBranch      = "terrakube/search-prod"
	testEnrollmentSelector        = "suburban/search-qa"
	testEnrollmentService         = "search"
	testEnrollmentDeployment      = "search-qa"
	testEnrollmentEnabled         = `"enabled":true`
	testEnrollmentDisabled        = `"enabled":false`
	testEnrollmentShowCommand     = "show"
	testEnrollmentObjectSeparator = ":"
	testEnrollmentFilename        = ".github/terrakube/enrollments.json"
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
			name:      "different branch",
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
				git := func(_ context.Context, invocation command) error {
					if !slices.Equal(
						invocation.args,
						[]string{
							testEnrollmentShowCommand,
							testEnrollmentCommit + testEnrollmentObjectSeparator + testEnrollmentFilename,
						},
					) {
						t.Fatalf("expected enrollment at verified commit, got %v", invocation.args)
					}

					_, err := io.WriteString(invocation.output, test.catalog)

					return err
				}
				selected := deployment{
					selector:  testEnrollmentSelector,
					workspace: test.workspace,
					branch:    test.branch,
				}
				identity, err := requireEnrollment(t.Context(), git, testEnrollmentCommit, selected)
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
