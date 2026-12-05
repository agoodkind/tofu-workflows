package terrakubeexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

const (
	testRunProvidersCommand = "providers"
	testRunInstallCommand   = "install"
	testRunInitCommand      = "init"
	testRunPlanCommand      = "plan"
	testRunApplyCommand     = "apply"
	testRunVerifyCall       = "verify"
	testRunHealthCall       = "health"
	testRunCommit           = "0123456789abcdef0123456789abcdef01234567"
	testRunVerificationErr  = "health response timed out"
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
		healthError error
		checkHealth bool
		want        []string
		progress    []string
		fail        bool
	}{
		{
			name:   "changes",
			status: processStatusError(testRunChangesPending),
			progress: []string{
				"OpenTofu is planning",
				"OpenTofu is applying its saved plan",
				"OpenTofu applied its saved plan",
			},
			want: []string{
				testRunProvidersCommand,
				testRunInitCommand,
				testRunPlanCommand,
				testRunVerifyCall,
				testRunApplyCommand,
			},
		},
		{
			name:        "healthy after apply",
			status:      processStatusError(testRunChangesPending),
			checkHealth: true,
			want: []string{
				testRunProvidersCommand,
				testRunInitCommand,
				testRunPlanCommand,
				testRunVerifyCall,
				testRunApplyCommand,
				testRunHealthCall,
			},
			progress: []string{
				"OpenTofu applied its saved plan",
				"Application health verification passed",
			},
		},
		{
			name:        "unhealthy after apply",
			status:      processStatusError(testRunChangesPending),
			checkHealth: true,
			healthError: errors.New(testRunVerificationErr),
			want: []string{
				testRunProvidersCommand,
				testRunInitCommand,
				testRunPlanCommand,
				testRunVerifyCall,
				testRunApplyCommand,
				testRunHealthCall,
			},
			progress: []string{
				"OpenTofu applied its saved plan",
				"OpenTofu applied changes but application health verification failed",
			},
			fail: true,
		},
		{
			name:        "apply error",
			status:      processStatusError(testRunChangesPending),
			applyError:  processStatusError(testRunPlanFailed),
			checkHealth: true,
			progress:    []string{"OpenTofu apply failed"},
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
			name:        "no changes",
			checkHealth: true,
			progress:    []string{"OpenTofu plan found no changes"},
			want:        []string{testRunProvidersCommand, testRunInitCommand, testRunPlanCommand},
		},
		{
			name:        "plan error",
			status:      processStatusError(testRunPlanFailed),
			checkHealth: true,
			progress:    []string{"OpenTofu plan failed"},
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
				var progress bytes.Buffer
				planPath := testRunPlanPath
				selected := deployment{selector: testRunSelector}

				job := operation{
					selected:     selected,
					paths:        jobPaths{root: testRunRoot},
					initReadOnly: true,
					output:       io.Discard,
					publishPlan:  func() error { return nil },
					progress: slog.New(slog.NewTextHandler(&progress, nil)).With(
						logCommitField,
						testRunCommit,
						logWorkspaceField,
						testRunSelector,
					),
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

				if test.checkHealth {
					job.checkHealth = func(context.Context) error {
						calls = append(calls, testRunHealthCall)

						return test.healthError
					}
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

				for _, message := range test.progress {
					if !strings.Contains(
						progress.String(),
						"msg=\""+message+"\" commit="+testRunCommit+" workspace="+testRunSelector,
					) {
						t.Fatalf(
							"missing progress %q for %s/%s in %s",
							message,
							testRunSelector,
							testRunCommit,
							&progress,
						)
					}
				}

				if test.healthError != nil && !errors.Is(err, test.healthError) {
					t.Fatalf("expected health failure after apply, got %v", err)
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
