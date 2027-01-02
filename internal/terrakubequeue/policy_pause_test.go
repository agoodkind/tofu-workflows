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

	if !jobs[0].counts.hasCounts || jobs[0].counts.change != 1 {
		t.Fatalf("counts = %+v, want hasCounts=true change=1", jobs[0].counts)
	}

	cfg := planConfig{
		dashboardURL: "https://dashboard.tf.example",
		organization: submitTestOrgID,
	}

	heading, gates, outcomeErr, fatalErr := NewService(Dependencies{
		Environment: func(string) string { return "" },
	}).evaluatePlanOutcome(
		t.Context(),
		&planComment{},
		cfg,
		nil,
		jobs,
	)
	if fatalErr != nil || outcomeErr != nil {
		t.Fatalf(
			"evaluatePlanOutcome() = (%q, %+v, %v, %v), want nil errors",
			heading,
			gates,
			outcomeErr,
			fatalErr,
		)
	}

	status, conclusion := planCheckStatus(&jobs[0], planGateState{}, true)
	if status != workflowCompletedStatus || conclusion != checkConclusionSuccess {
		t.Fatalf("planCheckStatus = (%q, %q), want completed/success", status, conclusion)
	}

	destructiveJob := jobs[0]
	destructiveJob.counts = resourceCounts{hasCounts: true, destroy: 1}
	blockedStatus, blockedConclusion := planCheckStatus(
		&destructiveJob,
		planGateState{destroyBlocked: true},
		true,
	)
	if blockedStatus != workflowCompletedStatus || blockedConclusion != checkConclusionFailure {
		t.Fatalf(
			"destructive waitingApproval planCheckStatus = (%q, %q), want completed/failure",
			blockedStatus,
			blockedConclusion,
		)
	}

	publisher := newPlanCheckPublisher(githubClient{}, 42, "abc", cfg, true)
	title, summary, _ := publisher.formatOutput(&jobs[0], planGateState{}, true)
	if title != summaryWaitingApproval ||
		!strings.Contains(summary, "runs/401") ||
		!strings.Contains(summary, "Policy check flagged this plan in Terrakube") {
		t.Fatalf("formatOutput = title=%q summary=%q", title, summary)
	}

	pages, err := renderPlanResults(heading, "abcdef1234567890", cfg, jobs, false, nil)
	if err != nil {
		t.Fatalf("renderPlanResults() error = %v", err)
	}

	if len(pages) == 0 ||
		!strings.Contains(pages[0], "Merging this pull request will pause the post-merge apply") ||
		!strings.Contains(pages[0], "`secrets-protected`") {
		t.Fatalf("renderPlanResults() missing maintenance warning: %q", strings.Join(pages, "\n"))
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

func TestRejectStalePlanJobsRejectsOnlyPlanTemplateWaitingApproval(t *testing.T) {
	var rejected []string

	client := apiClient{
		BaseURL:      "https://api.tf.example/api/v1",
		Organization: submitTestOrgID,
		Workspace:    submitTestAlphaWSID,
		Template:     submitTestTemplateID,
		Token: func(_ context.Context, _ string) (string, error) {
			return "token", nil
		},
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/job"):
					filter := req.URL.Query().Get(jobFilterParameter)
					if !strings.Contains(filter, "templateReference=="+testPlanTemplateID) ||
						!strings.Contains(filter, "status==waitingApproval") {
						t.Fatalf("unexpected job filter = %q", filter)
					}

					body := `{"data":[` +
						`{"type":"job","id":"4276","attributes":{"status":"waitingApproval","templateReference":"` +
						testPlanTemplateID +
						`"},"relationships":{"workspace":{"data":{"type":"workspace","id":"` +
						submitTestAlphaWSID + `"}}}},` +
						`{"type":"job","id":"4296","attributes":{"status":"waitingApproval","templateReference":"` +
						submitTestTemplateID +
						`"},"relationships":{"workspace":{"data":{"type":"workspace","id":"` +
						submitTestAlphaWSID + `"}}}}` +
						`]}`

					return jsonResponse(http.StatusOK, body), nil
				case req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/job/4276"):
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						t.Fatalf("read PATCH body: %v", err)
					}

					if !strings.Contains(string(raw), `"status":"rejected"`) {
						t.Fatalf("PATCH body = %s, want rejected status", raw)
					}

					rejected = append(rejected, "4276")

					return &http.Response{
						StatusCode: http.StatusNoContent,
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				default:
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())

					return nil, nil
				}
			}),
		},
	}

	if err := rejectStalePlanJobs(
		t.Context(),
		client,
		testPlanTemplateID,
		"secrets-config",
	); err != nil {
		t.Fatalf("rejectStalePlanJobs() error = %v", err)
	}

	if len(rejected) != 1 || rejected[0] != "4276" {
		t.Fatalf("rejected = %v, want [4276]", rejected)
	}
}
