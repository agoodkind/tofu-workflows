package terrakubeexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

const (
	testRunProvidersCommand    = "providers"
	testRunInstallCommand      = "install"
	testRunInitCommand         = "init"
	testRunPlanCommand         = "plan"
	testRunApplyCommand        = "apply"
	testRunVerifyCall          = "verify"
	testRunReceiptCall         = "receipt"
	testRunChangesPending      = 2
	testRunPlanFailed          = 1
	testRunPromotionChanged    = "promotion changed"
	testRunPlanPath            = "/private/deployment.tfplan"
	testRunRoot                = "/private"
	testRunSelector            = "suburban/tack-qa"
	testRunReadonlyFlag        = "-lockfile=readonly"
	testRunPlanOutputPrefix    = "-out="
	testRunCommit              = "1111111111111111111111111111111111111111"
	testRunNewerCommit         = "2222222222222222222222222222222222222222"
	testRunPromotionBranch     = "terrakube/tack-qa"
	testRunFirstParentError    = "first-parent history"
	testRunPromotionTipError   = "promotion branch tip"
	testRunOrigin              = "https://github.com/agoodkind/configs"
	testRunMainRef             = "refs/remotes/origin/main"
	testRunRemoteCommand       = "remote get-url origin"
	testRunHeadCommand         = "rev-parse --verify HEAD^{commit}"
	testRunShallowCommand      = "rev-parse --is-shallow-repository"
	testRunShallowResponse     = "true"
	testRunFetchPrefix         = "fetch --no-tags --unshallow "
	testRunMainRefspecPrefix   = " +refs/heads/main:"
	testRunBranchRefspecPrefix = " +refs/heads/"
	testRunRemoteRefspecPrefix = ":refs/remotes/origin/"
	testRunPromotionTipPrefix  = "rev-parse --verify refs/remotes/origin/"
	testRunHistoryPrefix       = "rev-list --first-parent "
	testRunPreviewWorkspace    = "workspaceName=tack-qa-preview"
	testRunPromotionError      = "promotion branch"
	testRunSubcommandIndex     = 2
	testRunLineSeparator       = "\n"
	testRunArgumentSeparator   = " "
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
			name:       "apply error cannot emit a plan receipt",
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
				testRunReceiptCall,
			},
			fail: true,
		},
		{
			name:        "promotion changed",
			status:      processStatusError(testRunChangesPending),
			verifyError: errors.New(testRunPromotionChanged),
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
					failPlan: func() error {
						calls = append(calls, testRunReceiptCall)

						return nil
					},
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

func TestCheckoutRejectsACommitOutsideTrustedMainFirstParent(t *testing.T) {
	for _, test := range []struct {
		name      string
		history   string
		tip       string
		wantError string
	}{
		{
			name:    "first parent",
			history: testRunNewerCommit + testRunLineSeparator + testRunCommit,
			tip:     testRunCommit,
		},
		{
			name:      "only a merged side branch",
			history:   testRunNewerCommit,
			tip:       testRunCommit,
			wantError: testRunFirstParentError,
		},
		{
			name:      "promotion advanced",
			history:   testRunNewerCommit + testRunLineSeparator + testRunCommit,
			tip:       testRunNewerCommit,
			wantError: testRunPromotionTipError,
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				responses := map[string]string{
					testRunRemoteCommand:  testRunOrigin,
					testRunHeadCommand:    testRunCommit,
					testRunShallowCommand: testRunShallowResponse,
					testRunFetchPrefix + testRunOrigin + testRunMainRefspecPrefix + testRunMainRef +
						testRunBranchRefspecPrefix + testRunPromotionBranch + testRunRemoteRefspecPrefix + testRunPromotionBranch: "",
					testRunPromotionTipPrefix + testRunPromotionBranch: test.tip,
					testRunHistoryPrefix + testRunMainRef:              test.history,
				}
				git := func(_ context.Context, task command) error {
					key := strings.Join(task.args, testRunArgumentSeparator)
					response, exists := responses[key]
					if !exists {
						t.Fatalf("unexpected Git command %q", key)
					}

					_, err := fmt.Fprintln(task.output, response)

					return err
				}
				result, err := verifyCheckout(
					t.Context(),
					git,
					testRunOrigin,
					testRunPromotionBranch,
				)
				if test.wantError != "" {
					if err == nil || !strings.Contains(err.Error(), test.wantError) {
						t.Fatalf("checkout verification error = %v; want %s", err, test.wantError)
					}

					return
				}

				if err != nil || result != testRunCommit {
					t.Fatalf("checkout verification = %q, %v; want %s", result, err, testRunCommit)
				}
			},
		)
	}
}

func TestPreviewWorkspaceCannotSelectDeploymentCredentials(t *testing.T) {
	environment := []string{testRunPreviewWorkspace}
	err := Run(t.Context(), []string{testRunSelector}, environment, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), testRunPromotionError) {
		t.Fatalf("expected mismatched deployment workspace refusal, got %v", err)
	}
}
