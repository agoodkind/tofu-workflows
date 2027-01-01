package terrakubequeue

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/google/go-github/v93/github"
)

type fakePlanChecksAPI struct {
	runs       []github.CheckRun
	createHits int
	updateHits int
}

func (api *fakePlanChecksAPI) handler(t *testing.T) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
			checkName := r.URL.Query().Get("check_name")

			filtered := make([]github.CheckRun, 0, len(api.runs))
			for _, run := range api.runs {
				if checkName == "" || run.GetName() == checkName {
					filtered = append(filtered, run)
				}
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": len(filtered),
				"check_runs":  filtered,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/check-runs"):
			api.createHits++
			var run github.CheckRun
			if err := json.NewDecoder(r.Body).Decode(&run); err != nil {
				t.Fatal(err)
			}

			id := int64(len(api.runs) + 1)
			run.ID = new(id)
			run.HTMLURL = new(fmt.Sprintf("https://github.com/example/configuration/runs/%d", id))
			api.runs = append(api.runs, run)
			_ = json.NewEncoder(w).Encode(run)
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/check-runs/"):
			api.updateHits++
			var id int64
			if _, err := fmt.Sscanf(
				r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:],
				"%d",
				&id,
			); err != nil {
				t.Fatal(err)
			}

			var update github.CheckRun
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				t.Fatal(err)
			}

			existing := api.runs[id-1]
			update.ID = existing.ID
			update.HeadSHA = existing.HeadSHA
			update.ExternalID = existing.ExternalID
			update.HTMLURL = existing.HTMLURL
			api.runs[id-1] = update
			_ = json.NewEncoder(w).Encode(update)
		default:
			t.Fatalf("unexpected GitHub check request %s %s", r.Method, r.URL.Path)
		}
	})
}

func newTestPlanChecksClient(t *testing.T, server *httptest.Server) githubClient {
	t.Helper()

	client, err := newGitHubClientWithToken(
		func(key string) string {
			if key == githubAPIURLEnv {
				return server.URL
			}

			return ""
		},
		submitTestRepoName,
		testGitHubToken,
		server.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}

	return client
}

func TestPlanCheckPublisherLifecycleAndReuse(t *testing.T) {
	api := &fakePlanChecksAPI{}
	server := httptest.NewServer(api.handler(t))
	defer server.Close()

	client := newTestPlanChecksClient(t, server)
	cfg := planConfig{
		organization:    submitTestOrgID,
		dashboardURL:    testDashboardURL,
		compactComments: true,
	}
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	publisher := newPlanCheckPublisher(client, testPRNumber, headSHA, cfg, true)

	jobs := []trackedJob{
		{
			workspaceName: "alpha",
			workspaceID:   submitTestAlphaWSID,
			jobID:         "101",
			status:        reconcile.StatusPending,
		},
	}

	if err := publisher.syncProgress(t.Context(), jobs); err != nil {
		t.Fatal(err)
	}

	if api.createHits != 1 || api.runs[0].GetStatus() != "queued" ||
		jobs[0].checkURL != "https://github.com/example/configuration/runs/1" {
		t.Fatalf("expected queued check run with URL, got %+v %+v", api.runs, jobs[0].checkURL)
	}

	jobs[0].status = reconcile.StatusRunning
	if err := publisher.syncProgress(t.Context(), jobs); err != nil {
		t.Fatal(err)
	}

	if api.updateHits != 1 || api.runs[0].GetStatus() != "in_progress" {
		t.Fatalf("expected in_progress update, got %+v", api.runs[0])
	}

	jobs[0].status = reconcile.StatusCompleted
	jobs[0].counts = resourceCounts{hasCounts: true, add: 1, change: 2}
	jobs[0].output = "OpenTofu will perform the following actions:\n\n" +
		"  # null_resource.alpha will be created\n" +
		"  + resource \"null_resource\" \"alpha\" {}\n\n" +
		"Plan: 1 to add, 2 to change, 0 to destroy.\n"

	if err := publisher.finish(t.Context(), jobs, planGateState{}); err != nil {
		t.Fatal(err)
	}

	run := api.runs[0]
	if run.GetStatus() != "completed" || run.GetConclusion() != "success" ||
		run.GetName() != "Plan / alpha" ||
		run.Output.GetTitle() != "Plan: 1 to add, 2 to change, 0 to destroy" ||
		!strings.Contains(run.Output.GetSummary(), "/runs/101") ||
		!strings.Contains(run.Output.GetText(), "```diff") {
		t.Fatalf("unexpected completed check run: %+v", run)
	}

	// A fresh publisher on the same commit reuses the existing Check Run instead of duplicating it.
	rerun := newPlanCheckPublisher(client, testPRNumber, headSHA, cfg, true)
	if err := rerun.finish(t.Context(), jobs, planGateState{}); err != nil {
		t.Fatal(err)
	}

	if api.createHits != 1 || len(api.runs) != 1 {
		t.Fatalf(
			"expected Check Run reuse, got createHits=%d count=%d",
			api.createHits,
			len(api.runs),
		)
	}

	pages, err := renderPlanResults(planCommentHeading, headSHA, cfg, jobs, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	body := strings.Join(pages, "\n")
	if !strings.Contains(body, `<th>GitHub Check</th><th>Terrakube Run</th>`) ||
		!strings.Contains(
			body,
			`<a href="https://github.com/example/configuration/runs/1">1</a>`,
		) ||
		!strings.Contains(body, `/runs/101">101</a>`) ||
		strings.Contains(body, "<details>") {
		t.Fatalf("expected compact comment with both links and no details blocks, got:\n%s", body)
	}
}

func TestPlanCheckPublisherGateFailuresAndTruncation(t *testing.T) {
	api := &fakePlanChecksAPI{}
	server := httptest.NewServer(api.handler(t))
	defer server.Close()

	client := newTestPlanChecksClient(t, server)
	cfg := planConfig{
		organization: submitTestOrgID,
		dashboardURL: testDashboardURL,
	}
	headSHA := "fedcba9876543210fedcba9876543210fedcba98"
	publisher := newPlanCheckPublisher(client, testPRNumber, headSHA, cfg, true)

	longLine := "  + line = \"" + strings.Repeat("x", 200) + "\"\n"
	longDiff := "OpenTofu will perform the following actions:\n\n" +
		strings.Repeat(longLine, 400) +
		"Plan: 1 to add, 0 to change, 0 to destroy.\n"

	jobs := []trackedJob{
		{
			workspaceName: "alpha",
			workspaceID:   submitTestAlphaWSID,
			jobID:         "201",
			status:        reconcile.StatusCompleted,
			counts:        resourceCounts{hasCounts: true, add: 1},
			output:        longDiff,
		},
		{
			workspaceName: "beta",
			workspaceID:   submitTestBetaWSID,
			jobID:         "202",
			status:        reconcile.StatusCompleted,
			counts:        resourceCounts{hasCounts: true, destroy: 2},
			output:        "OpenTofu will perform the following actions:\n  - resource \"null_resource\" \"beta\" {}\nPlan: 0 to add, 0 to change, 2 to destroy.\n",
		},
	}

	if err := publisher.finish(
		t.Context(),
		jobs,
		planGateState{destroyBlocked: true},
	); err != nil {
		t.Fatal(err)
	}

	if api.runs[0].GetConclusion() != "success" {
		t.Fatalf("expected non-destroying alpha to pass, got %s", api.runs[0].GetConclusion())
	}

	alphaText := api.runs[0].Output.GetText()
	if len(alphaText) > maxCheckOutputBytes ||
		!strings.HasSuffix(alphaText, "\n```") ||
		!strings.Contains(alphaText, "output truncated") {
		t.Fatalf("expected truncated fenced diff under limit, len=%d", len(alphaText))
	}

	if api.runs[1].GetConclusion() != "failure" ||
		!strings.Contains(api.runs[1].Output.GetTitle(), allowDestroyLabel) {
		t.Fatalf("expected beta destroy gate failure, got %+v", api.runs[1])
	}
}
