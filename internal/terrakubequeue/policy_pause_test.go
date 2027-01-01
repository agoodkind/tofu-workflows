package terrakubequeue

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const testPolicyStepUUID = "77777777-7777-4000-8000-777777777777"

func TestWaitingApprovalSettlesPRPlanAndCapturesPolicyOutput(t *testing.T) {
	client := apiClient{
		BaseURL:      "https://api.tf.example/api/v1",
		Organization: submitTestOrgID,
		Workspace:    submitTestAlphaWSID,
		Template:     testPlanTemplateID,
		Token: func(_ context.Context, _ string) (string, error) {
			return "token", nil
		},
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/job/401/step"):
					body := `{"data":[` +
						`{"type":"step","id":"` + testPlanStepUUID +
						`","attributes":{"name":"Plan","status":"completed"}},` +
						`{"type":"step","id":"` + testPolicyStepUUID +
						`","attributes":{"name":"Policy Evaluation","status":"completed"}}` +
						`]}`

					return jsonResponse(http.StatusOK, body), nil
				case strings.Contains(req.URL.Path, testPlanStepUUID):
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(
							strings.NewReader("Plan: 0 to add, 1 to change, 0 to destroy.\n"),
						),
					}, nil
				case strings.Contains(req.URL.Path, testPolicyStepUUID):
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(
							strings.NewReader(
								"soft_mandatory violation: critical resource requires override\n",
							),
						),
					}, nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}

	jobs := []trackedJob{
		{
			workspaceName: "secrets-protected",
			workspaceID:   submitTestAlphaWSID,
			jobID:         "401",
			status:        reconcile.StatusWaitingApproval,
		},
	}

	waitCalls := 0
	polling := jobPolling{
		plans: jobs,
		wait: func(_ context.Context) error {
			waitCalls++

			return errors.New("PR plan should not keep polling waitingApproval")
		},
	}

	if err := NewService(Dependencies{}).pollTrackedJobs(
		t.Context(),
		client,
		"https://dashboard.tf.example",
		jobs,
		polling,
	); err != nil {
		t.Fatalf("pollTrackedJobs() error = %v", err)
	}

	if waitCalls != 0 {
		t.Fatalf("waitCalls = %d, want 0", waitCalls)
	}

	if jobs[0].status != reconcile.StatusWaitingApproval {
		t.Fatalf("status = %q, want %q", jobs[0].status, reconcile.StatusWaitingApproval)
	}

	if !strings.Contains(jobs[0].output, "Policy evaluation") ||
		!strings.Contains(jobs[0].output, "soft_mandatory violation") {
		t.Fatalf("plan output missing policy output: %q", jobs[0].output)
	}

	cfg := planConfig{
		dashboardURL: "https://dashboard.tf.example",
		organization: submitTestOrgID,
	}
	waitErr := waitingApprovalJobsError(t.Context(), cfg, jobs)
	if !errors.Is(waitErr, errPolicyApprovalRequired) ||
		!strings.Contains(waitErr.Error(), "runs/401") {
		t.Fatalf("waitingApprovalJobsError() = %v", waitErr)
	}

	status, conclusion := planCheckStatus(&jobs[0], planGateState{}, true)
	if status != workflowCompletedStatus || conclusion != checkConclusionFailure {
		t.Fatalf("planCheckStatus = (%q, %q), want completed/failure", status, conclusion)
	}

	publisher := newPlanCheckPublisher(githubClient{}, 42, "abc", cfg, true)
	title, summary, _ := publisher.formatOutput(&jobs[0], planGateState{}, true)
	if title != summaryWaitingApproval ||
		!strings.Contains(summary, "runs/401") ||
		!strings.Contains(summary, "Policy check paused this plan in Terrakube") {
		t.Fatalf("formatOutput = title=%q summary=%q", title, summary)
	}

	applyPending, err := countPendingJobs(t.Context(), jobs)
	if err != nil || applyPending != 1 {
		t.Fatalf(
			"apply countPendingJobs(waitingApproval) = (%d, %v), want (1, nil)",
			applyPending,
			err,
		)
	}
}
