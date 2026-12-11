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
	deployArgs     []string
	matrixCheckout string
	matrixPreview  bool
	affectedArgs   []string
	submitArgs     []string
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
	_ context.Context,
	checkout string,
	base string,
	head string,
) error {
	operations.submitArgs = []string{checkout, base, head}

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
		targetCommitEnv,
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
	inputSHA := "dddddddddddddddddddddddddddddddddddddddd"
	overrideSHA := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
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
			name: "workflow_dispatch with explicit TERRAKUBE_TARGET_COMMIT",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				githubEventNameEnv: workflowDispatchEvent,
				targetCommitEnv:    "  " + overrideSHA + "  ",
				githubSHAEnv:       githubSHA,
			},
			eventBody:    `{"inputs":{"commit":"` + inputSHA + `"}}`,
			wantCheckout: workspaceDir,
			wantBase:     overrideSHA,
			wantHead:     overrideSHA,
		},
		{
			name: "workflow_dispatch with inputs.commit in event JSON",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				githubEventNameEnv: workflowDispatchEvent,
				githubSHAEnv:       githubSHA,
			},
			eventBody:    `{"inputs":{"commit":"` + inputSHA + `"}}`,
			wantCheckout: workspaceDir,
			wantBase:     inputSHA,
			wantHead:     inputSHA,
		},
		{
			name: "workflow_dispatch falls back to GITHUB_SHA",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				githubEventNameEnv: workflowDispatchEvent,
				githubSHAEnv:       githubSHA,
			},
			eventBody:    `{"inputs":{}}`,
			wantCheckout: workspaceDir,
			wantBase:     githubSHA,
			wantHead:     githubSHA,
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
				githubEventNameEnv: workflowDispatchEvent,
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
			name: "workflow_dispatch missing commit and GITHUB_SHA",
			env: map[string]string{
				githubWorkspaceEnv: workspaceDir,
				githubEventNameEnv: workflowDispatchEvent,
			},
			wantErr: errMissingCommit,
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
