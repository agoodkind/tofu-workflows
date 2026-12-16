package terrakubequeue

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

func TestStreamSkipsPendingStepUntilRunning(t *testing.T) {
	largePlanBuffer := strings.Repeat("plan resource line\n", 14000)
	applyRunningOutput := "Modifying...\n"
	applyFailedOutput := "Modifying...\n╷\n│ Error: provider rejected apply\n╵\n"

	tkMock := newMockTerrakubeHTTP(testDeployOIDCToken)
	mockJob := &mockTerrakubeJob{
		id:          "301",
		workspaceID: submitTestAlphaWSID,
		statuses:    []reconcile.Status{reconcile.StatusRunning},
		steps: []jobStep{
			{ID: testPlanStepUUID, Name: "Plan", Status: "running"},
			{ID: testApplyStepUUID, Name: "Apply", Status: stepStatusPending},
		},
		stepOutputs: map[string]string{
			testPlanStepUUID:  largePlanBuffer,
			testApplyStepUUID: largePlanBuffer,
		},
	}
	tkMock.addJob(mockJob)

	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	client := apiClient{
		BaseURL:      tkServer.URL + "/api/v1",
		Organization: submitTestOrgID,
		Workspace:    submitTestAlphaWSID,
		Audience:     deploymentAudience,
		Token:        func(context.Context, string) (string, error) { return testDeployOIDCToken, nil },
		Client:       tkServer.Client(),
	}

	var out bytes.Buffer
	streamer := newJobStreamer(&out)
	job := trackedJob{
		workspaceName: "alpha",
		workspaceID:   submitTestAlphaWSID,
		jobID:         "301",
		status:        reconcile.StatusRunning,
	}

	streamer.flushJobSteps(t.Context(), client, job, false)

	applyHeader := "==> [alpha] Run #301 - Apply\n"
	if strings.Contains(out.String(), applyHeader) {
		t.Fatalf("pending Apply step unexpectedly streamed before running")
	}

	applyKey := job.jobID + stepKeySeparator + testApplyStepUUID
	if offset := streamer.offsets[applyKey]; offset != 0 {
		t.Fatalf("pending Apply step offset = %d, want 0", offset)
	}

	tkMock.mu.Lock()
	mockJob.steps = []jobStep{
		{ID: testPlanStepUUID, Name: "Plan", Status: stepStatusCompleted},
		{ID: testApplyStepUUID, Name: "Apply", Status: "running"},
	}
	mockJob.stepOutputs[testApplyStepUUID] = applyRunningOutput
	tkMock.mu.Unlock()

	streamer.flushJobSteps(t.Context(), client, job, false)

	tkMock.mu.Lock()
	mockJob.steps = []jobStep{
		{ID: testPlanStepUUID, Name: "Plan", Status: stepStatusCompleted},
		{ID: testApplyStepUUID, Name: "Apply", Status: stepStatusFailed},
	}
	mockJob.stepOutputs[testApplyStepUUID] = applyFailedOutput
	tkMock.mu.Unlock()

	job.status = reconcile.StatusFailed
	streamer.flushJobSteps(t.Context(), client, job, true)

	wantApplySection := applyHeader + applyFailedOutput
	if !strings.HasSuffix(out.String(), wantApplySection) {
		t.Fatalf(
			"streamed Apply output mismatch:\ngot suffix:\n%q\nwant suffix:\n%q",
			out.String()[max(0, len(out.String())-len(wantApplySection)-64):],
			wantApplySection,
		)
	}
}
