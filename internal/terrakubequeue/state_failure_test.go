package terrakubequeue

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

func TestSubmitReportsStateFailure(t *testing.T) {
	fixture := createSubmitFixture(t)
	backend := newMockTerrakubeHTTP(testDeployOIDCToken)
	backend.onSubmit = func(job *mockTerrakubeJob) {
		job.statuses = []reconcile.Status{reconcile.StatusPending, reconcile.StatusFailed}
		job.steps = []jobStep{{ID: testApplyStepUUID, Name: "Apply", Status: "failed"}}
		job.stepOutputs = map[string]string{
			testApplyStepUUID: "network: Creation complete after 1s\n" +
				"\x1b[31mError: Failed to save state\x1b[0m\r\n" +
				"Error saving state: HTTP error: 403\n" +
				"Error: Failed to persist state to backend\n" +
				"private backend response\n",
		}
	}

	server := httptest.NewTLSServer(backend)
	defer server.Close()

	summaryPath := filepath.Join(t.TempDir(), "summary.md")
	env := map[string]string{
		"GITHUB_ACTIONS":     "true",
		githubRepositoryEnv:  submitTestRepoName,
		apiURLEnv:            server.URL + "/api/v1",
		organizationIDEnv:    submitTestOrgID,
		templateIDEnv:        submitTestTemplateID,
		dashboardURLEnv:      testDashboardURL,
		githubStepSummaryEnv: summaryPath,
		commentPREnv:         "true",
	}

	var out bytes.Buffer
	queue := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(context.Context, string) (string, error) { return testDeployOIDCToken, nil },
		HTTPClient:  server.Client(),
		Wait:        func(context.Context) error { return nil },
		Output:      &out,
	})
	err := queue.Submit(t.Context(), fixture.local, fixture.betaEdit, fixture.betaEdit)
	if !errors.Is(err, errTerrakubeRunFailed) {
		t.Fatalf("expected a failed run, got %v", err)
	}

	const notice = "The state write failed (HTTP 403 Forbidden). " +
		"Verify remote state against live resources before retrying."
	line := "beta (job 301: failed) " + notice
	workspaceURL := testDashboardURL + "/organizations/" + submitTestOrgID +
		"/workspaces/" + submitTestBetaWSID
	if !strings.Contains(err.Error(), line) || !strings.Contains(err.Error(), workspaceURL) {
		t.Fatalf("unexpected failure summary: %v", err)
	}

	if !strings.Contains(out.String(), workspaceURL) {
		t.Fatalf(
			"expected failed apply output to include workspace URL %q, got %q",
			workspaceURL,
			out.String(),
		)
	}

	link := testDashboardURL + "/organizations/" + submitTestOrgID +
		"/workspaces/" + submitTestBetaWSID + "/runs/301"
	if strings.Count(out.String(), "::error::") != 1 ||
		!strings.Contains(out.String(), "::error::"+line+" "+link+"\n") {
		t.Fatalf("expected a single state failure annotation, got %q", out.String())
	}

	summary, readErr := os.ReadFile(summaryPath)
	if readErr != nil {
		t.Fatal(readErr)
	}

	if !strings.Contains(string(summary), "❌ "+notice) || !strings.Contains(string(summary), link) {
		t.Fatalf("missing state failure in apply summary: %s", summary)
	}
}

func TestStateFailureNotice(t *testing.T) {
	const heading = "│ Error: Failed to persist state to backend\n"
	const forbidden = "Error saving state: HTTP error: 403"
	const providerError = "Error: provider returned HTTP error: 403"

	for _, output := range []string{heading, heading + forbidden + " private text"} {
		got := stateFailureNotice(reconcile.StatusFailed, output)
		if got != stateFailureMessage+stateRecoveryAdvice {
			t.Errorf("expected generic notice, got %q", got)
		}
	}

	if got := stateFailureNotice(reconcile.StatusFailed, providerError); got != "" {
		t.Errorf("misclassified a provider error: %q", got)
	}

	if got := stateFailureNotice(reconcile.StatusCompleted, heading+forbidden); got != "" {
		t.Errorf("misclassified a successful apply: %q", got)
	}
}
