package terrakubequeue

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

func TestExecutorFailureComment(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusOK} {
		t.Run(
			http.StatusText(code),
			func(t *testing.T) {
				client := newRetryTestClient(func(req *http.Request) (*http.Response, error) {
					status := http.StatusOK
					body := `{"data":{"type":"job","id":"3493","attributes":{"status":"failed","dispatchLastError":"executor refused submission","updatedDate":"2026-12-30T18:53:30Z"}}}`
					if strings.Contains(req.URL.Path, "/tfoutput/") {
						status = code
						body = ""
					}

					return &http.Response{
						StatusCode: status,
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				})
				ctx := t.Context()
				snapshot, err := client.getJob(ctx, "3493")
				if err != nil {
					t.Fatal(err)
				}

				job := trackedJob{jobID: snapshot.ID, status: snapshot.Status, workspaceName: "dns"}
				start := time.Unix(0, 0)
				job.diagnostics.observe(reconcile.StatusQueue, start)
				job.diagnostics.record(snapshot, start.Add(time.Minute))
				stream := newJobStreamer(nil)
				steps := []jobStep{{Name: "Plan", ID: testPlanStepUUID, Status: stepStatusFailed}}
				if err := stream.updateStep(
					ctx,
					client,
					steps,
					job,
					&job,
					runKindPlan,
				); err != nil {
					t.Fatal(err)
				}

				cfg := planConfig{
					dashboardURL: "https://dashboard.tf.infra.goodkind.io",
					baseBranch:   "parent",
				}
				pages, err := renderPlanResults(
					planCommentHeading,
					"abc",
					cfg,
					[]trackedJob{job},
					false,
					nil,
				)
				if err != nil {
					t.Fatal(err)
				}

				for _, want := range []string{
					"queue",
					"00:01:00Z failed",
					"executor refused submission",
					"18:53:30Z",
					testPlanStepUUID,
					"job-3493-",
					"clickhouse-client",
					"Open executor logs",
					"targets <code>parent</code>",
					emptyOutputMessage,
				} {
					if !strings.Contains(pages[0], want) {
						t.Errorf("missing %q in %s", want, pages[0])
					}
				}
			},
		)
	}
}

func TestPlanProgressSummary(t *testing.T) {
	jobs := []trackedJob{
		{status: reconcile.StatusPending},
		{status: reconcile.StatusQueue},
		{status: reconcile.StatusRunning},
	}
	pages, err := renderPlanResults(
		planCommentHeading,
		"abc",
		planConfig{baseBranch: "main"},
		jobs,
		false,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(
		pages[0],
		"2 waiting to start (1 pending dispatch, 1 queued for startup) and 1 running",
	) ||
		strings.Contains(pages[0], "unapplied parent") {
		t.Fatal(pages[0])
	}
}
