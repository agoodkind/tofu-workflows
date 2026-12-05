package terrakubeexec

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
)

const (
	testRunProvidersCommand = "providers"
	testRunInstallCommand   = "install"
	testRunInitCommand      = "init"
	testRunPlanCommand      = "plan"
	testRunApplyCommand     = "apply"
	testRunVerifyCall       = "verify"
	testRunChangesPending   = 2
	testRunPlanFailed       = 1
	testRunCheckoutChanged  = "checkout changed"
	testRunPlanPath         = "/private/deployment.tfplan"
	testRunRoot             = "/private"
	testRunSelector         = "shop/qa"
	testRunReadonlyFlag     = "-lockfile=readonly"
	testRunPlanOutputPrefix = "-out="
	testRunPreviewWorkspace = "workspaceName=shop-qa-preview"
	testRunDeployWorkspace  = "workspaceName=shop-qa-deploy"
	testRunOtherBranch      = "branch=terrakube/shop-prod"
	testRunPromotionBranch  = "branch=terrakube/shop-qa"
	testRunSubcommandIndex  = 2
)

func TestDeployUsesSavedPlanOnlyAfterPlanAndSourceChecks(t *testing.T) {
	for _, test := range []struct {
		name        string
		status      error
		verifyError error
		applyError  error
		want        []string
		fail        bool
	}{
		{
			name:   "changes",
			status: processStatusError(testRunChangesPending),
			want: []string{
				testRunProvidersCommand,
				testRunInitCommand,
				testRunPlanCommand,
				testRunVerifyCall,
				testRunApplyCommand,
			},
		},
		{
			name:       "apply error",
			status:     processStatusError(testRunChangesPending),
			applyError: processStatusError(testRunPlanFailed),
			want: []string{
				testRunProvidersCommand,
				testRunInitCommand,
				testRunPlanCommand,
				testRunVerifyCall,
				testRunApplyCommand,
			},
			fail: true,
		},
		{
			name: "no changes",
			want: []string{testRunProvidersCommand, testRunInitCommand, testRunPlanCommand},
		},
		{
			name:   "plan error",
			status: processStatusError(testRunPlanFailed),
			want: []string{
				testRunProvidersCommand,
				testRunInitCommand,
				testRunPlanCommand,
			},
			fail: true,
		},
		{
			name:        "checkout changed",
			status:      processStatusError(testRunChangesPending),
			verifyError: errors.New(testRunCheckoutChanged),
			want: []string{
				testRunProvidersCommand,
				testRunInitCommand,
				testRunPlanCommand,
				testRunVerifyCall,
			},
			fail: true,
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				var calls []string
				planPath := testRunPlanPath
				selected := deployment{selector: testRunSelector}

				job := operation{
					selected:     selected,
					paths:        jobPaths{root: testRunRoot},
					initReadOnly: true,
					output:       io.Discard,
					publishPlan:  func() error { return nil },
					install: func(_ context.Context, task command) error {
						calls = append(calls, task.args[0])
						if !slices.Equal(
							task.args,
							[]string{testRunProvidersCommand, testRunInstallCommand},
						) {
							t.Fatalf("unexpected provider command: %v", task.args)
						}

						return nil
					},
					verify: func(_ context.Context) error {
						calls = append(calls, testRunVerifyCall)

						return test.verifyError
					},
					run: func(_ context.Context, task command) error {
						subcommand := task.args[testRunSubcommandIndex]
						calls = append(calls, subcommand)
						switch subcommand {
						case testRunInitCommand:
							if !slices.Contains(task.args, testRunReadonlyFlag) {
								t.Fatalf(
									"initialization did not protect tracked lock file: %v",
									task.args,
								)
							}
						case testRunPlanCommand:
							if !slices.Contains(task.args, testRunPlanOutputPrefix+planPath) {
								t.Fatalf("plan was not saved to %s: %v", planPath, task.args)
							}

							return test.status
						case testRunApplyCommand:
							if task.args[len(task.args)-1] != planPath {
								t.Fatalf("apply did not use saved plan: %v", task.args)
							}

							return test.applyError
						}

						return nil
					},
				}

				err := job.execute(t.Context())
				if (err != nil) != test.fail || !slices.Equal(calls, test.want) {
					t.Fatalf(
						"calls = %v, error = %v; want %v, failure = %v",
						calls,
						err,
						test.want,
						test.fail,
					)
				}
			},
		)
	}
}

func TestPreviewWorkspaceCannotSelectDeploymentCredentials(t *testing.T) {
	environment := []string{testRunPreviewWorkspace, testRunPromotionBranch}
	err := Run(t.Context(), []string{testRunSelector}, environment, io.Discard, io.Discard)
	if !errors.Is(err, errWorkspaceAndBranch) {
		t.Fatalf("expected mismatched deployment workspace refusal, got %v", err)
	}
}

func TestRunRejectsDifferentPromotionBranchBeforeCredentials(t *testing.T) {
	environment := []string{testRunDeployWorkspace, testRunOtherBranch}
	err := Run(t.Context(), []string{testRunSelector}, environment, io.Discard, io.Discard)
	if !errors.Is(err, errWorkspaceAndBranch) {
		t.Fatalf("expected deployment branch refusal, got %v", err)
	}
}
