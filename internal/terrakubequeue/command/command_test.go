package command

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue"
)

const (
	testCheckout          = "configs"
	testHelpDeployment    = "help"
	testHelpFlag          = "--help"
	testInvalidMode       = "invalid"
	testWorkspace         = "opentofu/qa"
	testBase              = "base"
	testHead              = "head"
	testFalseOutput       = "false\n"
	testEmptyMatrixOutput = "[]\n"
)

type recordingOperations struct {
	deployArgs            []string
	matrixCheckout        string
	matrixPreview         bool
	affectedArgs          []string
	submitArgs            []string
	submitCommentPR       bool
	submitCommentPRSet    bool
	submitCommitStatus    bool
	submitCommitStatusSet bool
	dispatchArgs          []string
	planRequest           *terrakubequeue.PlanRequest
}

func (operations *recordingOperations) Deploy(
	_ context.Context,
	deployment string,
	checkout string,
) error {
	operations.deployArgs = []string{deployment, checkout}

	return nil
}

func (operations *recordingOperations) Matrix(
	_ context.Context,
	checkout string,
	includeDisabled bool,
) ([]terrakubequeue.Target, error) {
	operations.matrixCheckout = checkout
	operations.matrixPreview = includeDisabled

	return nil, nil
}

func (operations *recordingOperations) Affected(
	_ context.Context,
	checkout string,
	root string,
	base string,
	head string,
) (bool, error) {
	operations.affectedArgs = []string{checkout, root, base, head}

	return false, nil
}

func (operations *recordingOperations) Submit(
	ctx context.Context,
	checkout string,
	base string,
	head string,
) error {
	operations.submitArgs = []string{checkout, base, head}
	operations.submitCommentPR, operations.submitCommentPRSet = terrakubequeue.CommentPR(ctx)
	operations.submitCommitStatus, operations.submitCommitStatusSet = terrakubequeue.CommitStatus(
		ctx,
	)

	return nil
}

func (operations *recordingOperations) Dispatch(
	_ context.Context,
	checkout string,
	base string,
	head string,
) error {
	operations.dispatchArgs = []string{checkout, base, head}

	return nil
}

func (operations *recordingOperations) Plan(
	_ context.Context,
	request terrakubequeue.PlanRequest,
) error {
	copied := request
	operations.planRequest = &copied

	return nil
}

func execute(t *testing.T, operations Operations, args ...string) (string, error) {
	t.Helper()

	cmd := New(operations)

	var output bytes.Buffer

	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)

	err := cmd.ExecuteContext(t.Context())

	return output.String(), err
}

func TestQueueDeploymentUsesPositionalName(t *testing.T) {
	for _, name := range []string{matrixDeployMode, testHelpDeployment} {
		t.Run(
			name,
			func(t *testing.T) {
				operations := &recordingOperations{}
				wantArgs := []string{name, testCheckout}

				output, err := execute(t, operations, deployCommandName, name, testCheckout)
				if err != nil || output != "" ||
					!reflect.DeepEqual(operations.deployArgs, wantArgs) {
					t.Fatalf(
						"deploy called with %v, output %q, error %v",
						operations.deployArgs,
						output,
						err,
					)
				}
			},
		)
	}
}

func TestQueueMatrixSelectsModeAndWritesAnEmptyArray(t *testing.T) {
	for _, mode := range []string{matrixDeployMode, matrixPreviewMode} {
		t.Run(
			mode,
			func(t *testing.T) {
				operations := &recordingOperations{}

				output, err := execute(t, operations, matrixCommandName, testCheckout, mode)
				if err != nil || output != testEmptyMatrixOutput {
					t.Fatalf("matrix output %q, error %v", output, err)
				}

				if operations.matrixCheckout != testCheckout ||
					operations.matrixPreview != (mode == matrixPreviewMode) {
					t.Fatalf(
						"matrix called with %q, preview %v",
						operations.matrixCheckout,
						operations.matrixPreview,
					)
				}
			},
		)
	}
}

func TestQueueAffectedWritesTheResult(t *testing.T) {
	operations := &recordingOperations{}
	args := []string{testCheckout, testWorkspace, testBase, testHead}
	output, err := execute(t, operations, append([]string{affectedCommandName}, args...)...)
	if err != nil || output != testFalseOutput ||
		!reflect.DeepEqual(operations.affectedArgs, args) {
		t.Fatalf(
			"affected called with %v, output %q, error %v",
			operations.affectedArgs,
			output,
			err,
		)
	}
}

func TestQueueSubmitPassesCheckoutAndRange(t *testing.T) {
	operations := &recordingOperations{}
	args := []string{testCheckout, testBase, testHead}
	output, err := execute(t, operations, append([]string{submitCommandName}, args...)...)
	if err != nil || output != "" || !reflect.DeepEqual(operations.submitArgs, args) {
		t.Fatalf("submit called with %v, output %q, error %v", operations.submitArgs, output, err)
	}
}

func TestQueueRejectsInvalidArgumentsBeforeCallingOperations(t *testing.T) {
	for _, scenario := range []struct {
		name string
		args []string
		want error
	}{
		{name: "positional args on queue noun", args: []string{matrixDeployMode, testCheckout}},
		{name: "missing deploy checkout", args: []string{deployCommandName, matrixDeployMode}},
		{name: "missing matrix mode", args: []string{matrixCommandName, testCheckout}},
		{
			name: "invalid matrix mode",
			args: []string{matrixCommandName, testCheckout, testInvalidMode},
			want: errMatrixMode,
		},
		{
			name: "missing head",
			args: []string{affectedCommandName, testCheckout, testWorkspace, testBase},
		},
		{
			name: "missing submit head",
			args: []string{submitCommandName, testCheckout, testBase},
		},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				operations := &recordingOperations{}

				output, err := execute(t, operations, scenario.args...)
				if err == nil || (scenario.want != nil && !errors.Is(err, scenario.want)) {
					t.Fatalf("invalid arguments returned error %v", err)
				}

				if output != "" || !reflect.DeepEqual(*operations, recordingOperations{}) {
					t.Fatalf(
						"invalid arguments called operations %v or wrote %q",
						operations,
						output,
					)
				}
			},
		)
	}
}

func TestQueueHelpFlagShowsUsage(t *testing.T) {
	operations := &recordingOperations{}

	output, err := execute(t, operations, testHelpFlag)
	if err != nil || !strings.Contains(output, rootUsage) ||
		!strings.Contains(output, deployCommandName) ||
		operations.deployArgs != nil {
		t.Fatalf(
			"help called deployment with %v, output %q, error %v",
			operations.deployArgs,
			output,
			err,
		)
	}
}

func clearSubmitActionEnv(t *testing.T) {
	t.Helper()

	for _, key := range []string{
		checkoutPathEnv,
		githubWorkspaceEnv,
		githubEventNameEnv,
		githubEventPathEnv,
		githubSHAEnv,
	} {
		t.Setenv(key, "")
	}
}

func writeEventFile(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestQueueSubmitDeclarativeGitHubActionsMode(t *testing.T) {
	beforeSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	afterSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	githubSHA := "cccccccccccccccccccccccccccccccccccccccc"
	workspaceDir := filepath.Join(t.TempDir(), "workspace")
	absoluteDir := filepath.Join(t.TempDir(), "absolute-checkout")

	for _, tc := range []struct {
		name         string
		env          map[string]string
		eventBody    string
		wantCheckout string
		wantBase     string
		wantHead     string
	}{
		{
			name: "push event with before and after",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				checkoutPathEnv:    ".",
				githubEventNameEnv: pushEventName,
				githubSHAEnv:       githubSHA,
			},
			eventBody:    `{"before":"` + beforeSHA + `","after":"` + afterSHA + `"}`,
			wantCheckout: workspaceDir,
			wantBase:     beforeSHA,
			wantHead:     afterSHA,
		},
		{
			name: "push event with zero before SHA",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				checkoutPathEnv:    "configs",
				githubEventNameEnv: pushEventName,
				githubSHAEnv:       githubSHA,
			},
			eventBody:    `{"before":"` + zeroCommitSHA + `","after":"` + afterSHA + `"}`,
			wantCheckout: filepath.Join(workspaceDir, "configs"),
			wantBase:     afterSHA,
			wantHead:     afterSHA,
		},
		{
			name: "push event falls back to GITHUB_SHA when after is empty",
			env: map[string]string{
				checkoutPathEnv:    absoluteDir,
				githubEventNameEnv: pushEventName,
				githubSHAEnv:       githubSHA,
			},
			eventBody:    `{"before":"","after":""}`,
			wantCheckout: absoluteDir,
			wantBase:     githubSHA,
			wantHead:     githubSHA,
		},
		{
			name: "workflow_dispatch event with base and head inputs",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				checkoutPathEnv:    ".",
				githubEventNameEnv: workflowDispatchEvent,
			},
			eventBody:    `{"inputs":{"base":"` + beforeSHA + `","head":"` + afterSHA + `"}}`,
			wantCheckout: workspaceDir,
			wantBase:     beforeSHA,
			wantHead:     afterSHA,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				clearSubmitActionEnv(t)

				for key, value := range tc.env {
					t.Setenv(key, value)
				}

				if tc.eventBody != "" {
					t.Setenv(githubEventPathEnv, writeEventFile(t, tc.eventBody))
				}

				operations := &recordingOperations{}
				output, err := execute(t, operations, submitCommandName)
				wantArgs := []string{tc.wantCheckout, tc.wantBase, tc.wantHead}
				if err != nil || output != "" || !reflect.DeepEqual(
					operations.submitArgs,
					wantArgs,
				) {
					t.Fatalf(
						"submit called with %v (want %v), output %q, error %v",
						operations.submitArgs,
						wantArgs,
						output,
						err,
					)
				}
			},
		)
	}
}

func TestQueueSubmitDeclarativeErrors(t *testing.T) {
	workspaceDir := filepath.Join(t.TempDir(), "workspace")

	for _, tc := range []struct {
		name    string
		env     map[string]string
		wantErr error
		wantMsg string
	}{
		{
			name: "unsupported event name",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				githubEventNameEnv: "pull_request",
			},
			wantErr: errUnsupportedEvent,
			wantMsg: "pull_request",
		},
		{
			name: "empty event name",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
			},
			wantErr: errUnsupportedEvent,
		},
		{
			name: "missing checkout path and workspace",
			env: map[string]string{
				checkoutPathEnv:    ".",
				githubEventNameEnv: pushEventName,
				githubSHAEnv:       "cccccccccccccccccccccccccccccccccccccccc",
			},
			wantErr: errCheckoutPath,
		},
		{
			name: "push event missing GITHUB_EVENT_PATH",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				githubEventNameEnv: pushEventName,
			},
			wantErr: errMissingEventPath,
		},
		{
			name: "workflow_dispatch missing GITHUB_EVENT_PATH",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				githubEventNameEnv: "workflow_dispatch",
				githubSHAEnv:       "cccccccccccccccccccccccccccccccccccccccc",
			},
			wantErr: errMissingEventPath,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				clearSubmitActionEnv(t)

				for key, value := range tc.env {
					t.Setenv(key, value)
				}

				operations := &recordingOperations{}
				_, err := execute(t, operations, submitCommandName)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got error %v, want %v", err, tc.wantErr)
				}

				if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("error %q does not mention %q", err.Error(), tc.wantMsg)
				}

				if operations.submitArgs != nil {
					t.Fatalf("submit unexpectedly called with %v", operations.submitArgs)
				}
			},
		)
	}
}

func TestQueueSubmitCommentPRFlag(t *testing.T) {
	operations := &recordingOperations{}
	_, err := execute(
		t,
		operations,
		submitCommandName,
		"--comment-pr",
		testCheckout,
		testBase,
		testHead,
	)
	if err != nil {
		t.Fatalf("submit --comment-pr: %v", err)
	}

	if !operations.submitCommentPRSet || !operations.submitCommentPR {
		t.Fatalf(
			"comment-pr context = (%v, %v), want (true, true)",
			operations.submitCommentPR,
			operations.submitCommentPRSet,
		)
	}

	defaultOps := &recordingOperations{}
	_, err = execute(t, defaultOps, submitCommandName, testCheckout, testBase, testHead)
	if err != nil {
		t.Fatalf("submit default: %v", err)
	}

	if defaultOps.submitCommentPRSet {
		t.Fatalf("expected unset comment-pr context override when flag omitted")
	}
}

func TestQueueSubmitCommitStatusFlagAndDispatchCommand(t *testing.T) {
	beforeSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	afterSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	workspaceDir := filepath.Join(t.TempDir(), "workspace")

	t.Run(
		"submit --commit-status sets context override",
		func(t *testing.T) {
			operations := &recordingOperations{}
			_, err := execute(
				t,
				operations,
				submitCommandName,
				"--commit-status",
				testCheckout,
				testBase,
				testHead,
			)
			if err != nil {
				t.Fatalf("submit --commit-status: %v", err)
			}

			if !operations.submitCommitStatusSet || !operations.submitCommitStatus {
				t.Fatalf(
					"commit-status context = (%v, %v), want (true, true)",
					operations.submitCommitStatus,
					operations.submitCommitStatusSet,
				)
			}
		},
	)

	t.Run(
		"workflow_dispatch rejects missing base or head inputs",
		func(t *testing.T) {
			clearSubmitActionEnv(t)
			t.Setenv(githubWorkspaceEnv, workspaceDir)
			t.Setenv(githubEventNameEnv, workflowDispatchEvent)
			t.Setenv(
				githubEventPathEnv,
				writeEventFile(t, `{"inputs":{"base":"","head":"`+afterSHA+`"}}`),
			)

			operations := &recordingOperations{}
			_, err := execute(t, operations, submitCommandName)
			if !errors.Is(err, errMissingDispatchInputs) {
				t.Fatalf("got error %v, want %v", err, errMissingDispatchInputs)
			}
		},
	)

	t.Run(
		"dispatch push event passes checkout and commit range",
		func(t *testing.T) {
			clearSubmitActionEnv(t)
			t.Setenv(githubWorkspaceEnv, workspaceDir)
			t.Setenv(checkoutPathEnv, ".")
			t.Setenv(githubEventNameEnv, pushEventName)
			t.Setenv(
				githubEventPathEnv,
				writeEventFile(t, `{"before":"`+beforeSHA+`","after":"`+afterSHA+`"}`),
			)

			operations := &recordingOperations{}
			output, err := execute(t, operations, dispatchCommandName)
			want := []string{workspaceDir, beforeSHA, afterSHA}
			if err != nil || output != "" || !reflect.DeepEqual(operations.dispatchArgs, want) {
				t.Fatalf(
					"dispatch called with %v (want %v), output %q, err %v",
					operations.dispatchArgs,
					want,
					output,
					err,
				)
			}
		},
	)
}

func TestQueuePlanPositionalAndPullRequestEvent(t *testing.T) {
	baseSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	workspaceDir := filepath.Join(t.TempDir(), "workspace")

	t.Run(
		"explicit positional arguments",
		func(t *testing.T) {
			operations := &recordingOperations{}
			output, err := execute(
				t,
				operations,
				planCommandName,
				testCheckout,
				baseSHA,
				headSHA,
				"feat/my-pr",
				"42",
			)
			want := terrakubequeue.PlanRequest{
				Checkout: testCheckout,
				Base:     baseSHA,
				Head:     headSHA,
				Branch:   "feat/my-pr",
				PRNumber: 42,
			}
			if err != nil || output != "" || operations.planRequest == nil ||
				*operations.planRequest != want {
				t.Fatalf(
					"plan called with %+v (want %+v), output %q, err %v",
					operations.planRequest,
					want,
					output,
					err,
				)
			}
		},
	)

	t.Run(
		"pull_request event payload",
		func(t *testing.T) {
			clearSubmitActionEnv(t)
			t.Setenv(githubWorkspaceEnv, workspaceDir)
			t.Setenv(checkoutPathEnv, "configs")
			t.Setenv(githubEventNameEnv, pullRequestEventName)
			t.Setenv(
				githubEventPathEnv,
				writeEventFile(
					t,
					`{"pull_request":{"number":107,"base":{"sha":"`+baseSHA+`"},"head":{"sha":"`+headSHA+`","ref":"feat/plan-comment"}}}`,
				),
			)

			operations := &recordingOperations{}
			output, err := execute(t, operations, planCommandName)
			want := terrakubequeue.PlanRequest{
				Checkout: filepath.Join(workspaceDir, "configs"),
				Base:     baseSHA,
				Head:     headSHA,
				Branch:   "feat/plan-comment",
				PRNumber: 107,
			}
			if err != nil || output != "" || operations.planRequest == nil ||
				*operations.planRequest != want {
				t.Fatalf(
					"plan called with %+v (want %+v), output %q, err %v",
					operations.planRequest,
					want,
					output,
					err,
				)
			}
		},
	)

	t.Run(
		"plan argument and event errors",
		func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				args      []string
				env       map[string]string
				eventBody string
				wantErr   error
			}{
				{
					name:    "wrong positional count",
					args:    []string{planCommandName, testCheckout, baseSHA},
					wantErr: errPlanArgs,
				},
				{
					name: "invalid pr number",
					args: []string{
						planCommandName,
						testCheckout,
						baseSHA,
						headSHA,
						"feat/x",
						"0",
					},
					wantErr: errInvalidPRNumber,
				},
				{
					name: "unsupported event for plan",
					args: []string{planCommandName},
					env: map[string]string{
						githubWorkspaceEnv: workspaceDir,
						githubEventNameEnv: pushEventName,
					},
					wantErr: errUnsupportedEvent,
				},
				{
					name: "missing event path",
					args: []string{planCommandName},
					env: map[string]string{
						githubWorkspaceEnv: workspaceDir,
						githubEventNameEnv: pullRequestEventName,
					},
					wantErr: errMissingEventPath,
				},
				{
					name: "incomplete pull_request payload",
					args: []string{planCommandName},
					env: map[string]string{
						githubWorkspaceEnv: workspaceDir,
						githubEventNameEnv: pullRequestEventName,
					},
					eventBody: `{"pull_request":{"number":12,"base":{"sha":""},"head":{"sha":"` + headSHA + `","ref":"feat/x"}}}`,
					wantErr:   errMissingPullRequest,
				},
			} {
				t.Run(
					tc.name,
					func(t *testing.T) {
						clearSubmitActionEnv(t)

						for k, v := range tc.env {
							t.Setenv(k, v)
						}

						if tc.eventBody != "" {
							t.Setenv(githubEventPathEnv, writeEventFile(t, tc.eventBody))
						}

						operations := &recordingOperations{}
						_, err := execute(t, operations, tc.args...)
						if !errors.Is(err, tc.wantErr) {
							t.Fatalf("got error %v, want %v", err, tc.wantErr)
						}

						if operations.planRequest != nil {
							t.Fatalf("plan unexpectedly called with %+v", operations.planRequest)
						}
					},
				)
			}
		},
	)
}
