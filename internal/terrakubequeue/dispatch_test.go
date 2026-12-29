package terrakubequeue

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type recordedCommitStatus struct {
	sha         string
	state       string
	context     string
	description string
	targetURL   string
	authHeader  string
}

type recordedDispatch struct {
	workflow   string
	ref        string
	base       string
	head       string
	authHeader string
}

func TestDispatchOrdersCommitsPostsStatusesAndSkipsUnaffectedCommits(t *testing.T) {
	checkout, _, commitA, commitB, commitC := buildDispatchTestRepo(t)

	var statuses []recordedCommitStatus
	var dispatches []recordedDispatch

	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")

			if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/statuses/") {
				raw, _ := io.ReadAll(r.Body)
				var body struct {
					State       string `json:"state"`
					Context     string `json:"context"`
					Description string `json:"description"`
					TargetURL   string `json:"target_url"`
				}
				_ = json.Unmarshal(raw, &body)
				parts := strings.Split(r.URL.Path, "/statuses/")
				statuses = append(
					statuses,
					recordedCommitStatus{
						sha:         parts[1],
						state:       body.State,
						context:     body.Context,
						description: body.Description,
						targetURL:   body.TargetURL,
						authHeader:  r.Header.Get("Authorization"),
					},
				)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":1}`))

				return
			}

			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/dispatches") {
				raw, _ := io.ReadAll(r.Body)
				var body struct {
					Ref    string         `json:"ref"`
					Inputs map[string]any `json:"inputs"`
				}
				_ = json.Unmarshal(raw, &body)
				workflow := strings.TrimSuffix(
					strings.TrimPrefix(
						r.URL.Path,
						"/repos/example/configuration/actions/workflows/",
					),
					"/dispatches",
				)
				dispatches = append(
					dispatches,
					recordedDispatch{
						workflow:   workflow,
						ref:        body.Ref,
						base:       body.Inputs["base"].(string),
						head:       body.Inputs["head"].(string),
						authHeader: r.Header.Get("Authorization"),
					},
				)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(
					[]byte(
						`{"workflow_run_id":99,"html_url":"https://github.com/example/configuration/actions/runs/99"}`,
					),
				)

				return
			}

			w.WriteHeader(http.StatusNotFound)
		}),
	)
	defer server.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAPIURLEnv:     server.URL,
		githubAuthEnv:       "status-token",
		dispatchAuthEnv:     "dispatch-app-token",
		githubServerURLEnv:  "https://github.com",
		githubRunIDEnv:      "500",
	}
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		HTTPClient:  server.Client(),
	})

	initSHA := firstParentOf(t, checkout, commitA)
	if err := service.Dispatch(t.Context(), checkout, initSHA, commitC); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	wantDispatches := []recordedDispatch{
		{
			workflow:   defaultApplyWorkflowFile,
			ref:        defaultApplyRef,
			base:       initSHA,
			head:       commitA,
			authHeader: "Bearer dispatch-app-token",
		},
		{
			workflow:   defaultApplyWorkflowFile,
			ref:        defaultApplyRef,
			base:       commitB,
			head:       commitC,
			authHeader: "Bearer dispatch-app-token",
		},
	}
	if !reflect.DeepEqual(dispatches, wantDispatches) {
		t.Fatalf("dispatches = %+v, want %+v", dispatches, wantDispatches)
	}

	// Commit A: pending (dispatcher URL) then pending (apply run URL);
	// Commit B: success (no workspaces changed);
	// Commit C: pending (dispatcher URL) then pending (apply run URL).
	if len(statuses) != 5 {
		t.Fatalf("got %d status updates (%+v), want 5", len(statuses), statuses)
	}

	for _, status := range statuses {
		if status.authHeader != "Bearer status-token" || status.context != commitStatusContext {
			t.Fatalf("unexpected status auth/context: %+v", status)
		}
	}

	if statuses[1].sha != commitA || statuses[1].state != commitStatusPending ||
		statuses[1].targetURL != "https://github.com/example/configuration/actions/runs/99" {
		t.Fatalf("unexpected commit A final status: %+v", statuses[1])
	}

	if statuses[2].sha != commitB || statuses[2].state != commitStatusSuccess ||
		statuses[2].description != statusNoWorkspacesText {
		t.Fatalf("unexpected commit B status: %+v", statuses[2])
	}

	if statuses[4].sha != commitC || statuses[4].state != commitStatusPending {
		t.Fatalf("unexpected commit C final status: %+v", statuses[4])
	}
}

func buildDispatchTestRepo(t *testing.T) (string, string, string, string, string) {
	t.Helper()

	checkout, _, _ := createDependencyRepo(t, nil)
	initSHA := headSHAOf(t, checkout)
	commitA := addRepoCommit(
		t,
		checkout,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "a" {}` + "\n",
		},
		"change alpha",
	)
	commitB := addRepoCommit(
		t,
		checkout,
		map[string]string{
			submitTestUnrelatedFile: "docs update\n",
		},
		"change docs",
	)
	commitC := addRepoCommit(
		t,
		checkout,
		map[string]string{
			submitTestBetaRootHCL: `resource "null_resource" "b" {}` + "\n",
		},
		"change beta",
	)

	return checkout, initSHA, commitA, commitB, commitC
}
