package terrakubequeue

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

func TestStreamQueueWait(t *testing.T) {
	var out bytes.Buffer
	stream := newJobStreamer(&out)
	jobs := []trackedJob{
		{status: reconcile.StatusPending},
		{status: reconcile.StatusQueue},
		{status: reconcile.StatusRunning},
		{status: reconcile.StatusCompleted},
	}

	stream.reportWaiting(jobs, 59*time.Second)
	stream.reportWaiting(jobs, time.Minute)
	stream.reportWaiting(jobs, 75*time.Second)
	jobs[0].status = reconcile.StatusRunning
	stream.reportWaiting(jobs, 2*time.Minute)
	jobs[1].status = reconcile.StatusRunning
	stream.reportWaiting(jobs, 3*time.Minute)

	const want = "After 1m, Terrakube has 2 waiting to start (1 pending dispatch, 1 queued for startup) and 1 running.\n" +
		"After 2m, Terrakube has 1 waiting to start (0 pending dispatch, 1 queued for startup) and 2 running.\n"
	if out.String() != want {
		t.Fatalf("queue updates: got %q, want %q", out.String(), want)
	}
}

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

func TestStreamRetriesTerminalFailedStepOutput(t *testing.T) {
	tkMock := newMockTerrakubeHTTP(testDeployOIDCToken)
	mockJob := &mockTerrakubeJob{
		id:          "302",
		workspaceID: submitTestAlphaWSID,
		statuses:    []reconcile.Status{reconcile.StatusRunning},
		steps: []jobStep{
			{ID: testPlanStepUUID, Name: "Plan", Status: "running"},
		},
		stepOutputs: map[string]string{
			testPlanStepUUID: "Refreshing state...\n",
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
	sleepCalls := 0
	streamer.sleep = func(_ context.Context, _ time.Duration) bool {
		sleepCalls++
		tkMock.mu.Lock()
		mockJob.stepOutputs[testPlanStepUUID] = "Refreshing state...\nError: executor failed\n"
		tkMock.mu.Unlock()

		return true
	}

	job := trackedJob{
		workspaceName: "alpha",
		workspaceID:   submitTestAlphaWSID,
		jobID:         "302",
		status:        reconcile.StatusRunning,
	}
	streamer.flushJobSteps(t.Context(), client, job, false)

	tkMock.mu.Lock()
	mockJob.steps = []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: stepStatusFailed}}
	tkMock.mu.Unlock()
	job.status = reconcile.StatusFailed

	streamer.flushJobSteps(t.Context(), client, job, true)

	if sleepCalls != 1 {
		t.Fatalf("terminal retry sleep calls = %d, want 1", sleepCalls)
	}

	if !strings.Contains(out.String(), "Error: executor failed\n") {
		t.Fatalf("expected retried failure output in stream, got:\n%s", out.String())
	}
}
