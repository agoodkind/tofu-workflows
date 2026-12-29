package terrakubequeue

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

const (
	dagTestDeltaWSID   = "55555555-5555-4000-8000-555555555555"
	dagTestDeltaRoot   = "opentofu/delta"
	dagTestDeltaRootTF = "opentofu/delta/main.tf"
)

func createFourWorkspaceDAGRepo(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("init repo: %v", err)
	}

	enabled := true
	catalog := registry{
		Version: 1,
		Apps: []application{
			{
				Name:       "configs",
				Repository: submitTestRepoName,
				Deployments: []Target{
					{
						Name:        "alpha",
						Root:        "opentofu/alpha",
						WorkspaceID: submitTestAlphaWSID,
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "beta",
						Root:        "opentofu/beta",
						WorkspaceID: submitTestBetaWSID,
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{"alpha"},
					},
					{
						Name:        "delta",
						Root:        dagTestDeltaRoot,
						WorkspaceID: dagTestDeltaWSID,
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "gamma",
						Root:        "opentofu/gamma",
						WorkspaceID: depTestGammaWSID,
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{"delta"},
					},
				},
			},
		},
	}
	rawCatalog, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}

	initSHA := addRepoCommit(
		t,
		dir,
		map[string]string{
			registryPath:           string(rawCatalog) + "\n",
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" {}` + "\n",
			submitTestBetaRootHCL:  `resource "null_resource" "beta" {}` + "\n",
			dagTestDeltaRootTF:     `resource "null_resource" "delta" {}` + "\n",
			depTestGammaHCL:        `resource "null_resource" "gamma" {}` + "\n",
		},
		"initial enrollment",
	)
	if err := repo.Storer.SetReference(
		plumbing.NewHashReference(originMain, plumbing.NewHash(initSHA)),
	); err != nil {
		t.Fatalf("set origin/main: %v", err)
	}

	return dir, initSHA
}

func TestSubmitPerNodeDAGRunsIndependentBranchesWhenSiblingFails(t *testing.T) {
	dir, initSHA := createFourWorkspaceDAGRepo(t)
	commitAll := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
			submitTestBetaRootHCL:  `resource "null_resource" "beta" { triggers = { v = 1 } }` + "\n",
			dagTestDeltaRootTF:     `resource "null_resource" "delta" { triggers = { v = 1 } }` + "\n",
			depTestGammaHCL:        `resource "null_resource" "gamma" { triggers = { v = 1 } }` + "\n",
		},
		"change two independent chains",
	)

	fake := newDepFakeServer()
	fake.submitStatusByWS[submitTestAlphaWSID] = reconcile.StatusFailed
	fake.submitStatusByWS[dagTestDeltaWSID] = reconcile.StatusCompleted
	fake.submitStatusByWS[depTestGammaWSID] = reconcile.StatusCompleted
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error { return nil },
	)

	err := service.Submit(t.Context(), dir, initSHA, commitAll)
	if !errors.Is(err, errTerrakubeRunFailed) || !errors.Is(err, errUpstreamBlocked) {
		t.Fatalf("expected run failure and blocked downstream error, got %v", err)
	}

	wantSubmitted := []string{
		submitTestAlphaWSID + ":" + commitAll,
		dagTestDeltaWSID + ":" + commitAll,
		depTestGammaWSID + ":" + commitAll,
	}
	if !reflect.DeepEqual(fake.submitOrder, wantSubmitted) {
		t.Fatalf(
			"submitOrder = %v, want %v (beta blocked, gamma still runs)",
			fake.submitOrder,
			wantSubmitted,
		)
	}
}

func TestSubmitSkipsWorkspaceSupersededByNewerCompletedCommit(t *testing.T) {
	dir, initSHA := createFourWorkspaceDAGRepo(t)
	olderCommit := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
			dagTestDeltaRootTF:     `resource "null_resource" "delta" { triggers = { v = 1 } }` + "\n",
		},
		"older commit touching alpha and delta",
	)
	newerCommit := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 2 } }` + "\n",
		},
		"newer fix commit touching alpha",
	)

	fake := newDepFakeServer()
	fake.addJob(submitTestAlphaWSID, newerCommit, reconcile.StatusCompleted, "Apply complete!")
	fake.submitStatusByWS[dagTestDeltaWSID] = reconcile.StatusCompleted
	srv := httptest.NewTLSServer(fake.handler())
	defer srv.Close()

	summaryPath := filepath.Join(t.TempDir(), "summary.md")
	service := NewService(Dependencies{
		Environment: func(key string) string {
			switch key {
			case apiURLEnv:
				return srv.URL + "/api/v1"
			case organizationIDEnv:
				return submitTestOrgID
			case templateIDEnv:
				return submitTestTemplateID
			case promotionRepositoryEnv:
				return submitTestRepoName
			case githubStepSummaryEnv:
				return summaryPath
			default:
				return ""
			}
		},
		Token:      func(_ context.Context, _ string) (string, error) { return "tok", nil },
		HTTPClient: srv.Client(),
		Wait:       func(_ context.Context) error { return nil },
	})

	ctx := WithCommentPR(t.Context(), true)
	if err := service.Submit(ctx, dir, initSHA, olderCommit); err != nil {
		t.Fatalf("Submit() on superseded rerun = %v, want nil", err)
	}

	wantSubmitted := []string{dagTestDeltaWSID + ":" + olderCommit}
	if !reflect.DeepEqual(fake.submitOrder, wantSubmitted) {
		t.Fatalf("submitOrder = %v, want only unapplied delta %v", fake.submitOrder, wantSubmitted)
	}

	summaryBytes, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read step summary: %v", err)
	}

	if !strings.Contains(
		string(summaryBytes),
		"Skipped (superseded by "+shortCommitSHA(newerCommit)+")",
	) {
		t.Fatalf("step summary missing superseded notice:\n%s", string(summaryBytes))
	}
}

func TestCoupledDestroyErrorBlocksDirectAndTransitiveTeardowns(t *testing.T) {
	targets := []Target{
		{Name: "alpha", DependsOn: []string{}},
		{Name: "beta", DependsOn: []string{"alpha"}},
		{Name: "gamma", DependsOn: []string{"beta"}},
		{Name: "delta", DependsOn: []string{}},
	}

	t.Run(
		"allows independent workspaces both destroying resources",
		func(t *testing.T) {
			jobs := []trackedJob{
				{workspaceName: "alpha", counts: resourceCounts{hasCounts: true, destroy: 1}},
				{workspaceName: "delta", counts: resourceCounts{hasCounts: true, destroy: 2}},
			}

			pairs, err := coupledDestroyError(t.Context(), targets, jobs)
			if err != nil || len(pairs) != 0 {
				t.Fatalf("coupledDestroyError() = (%v, %v), want nil", pairs, err)
			}
		},
	)

	t.Run(
		"blocks direct and transitive upstream-downstream destroys and renders banner",
		func(t *testing.T) {
			jobs := []trackedJob{
				{
					workspaceName: "alpha",
					jobID:         "10",
					status:        reconcile.StatusCompleted,
					counts:        resourceCounts{hasCounts: true, destroy: 1},
				},
				{
					workspaceName: "gamma",
					jobID:         "11",
					status:        reconcile.StatusCompleted,
					counts:        resourceCounts{hasCounts: true, destroy: 1},
				},
			}

			pairs, err := coupledDestroyError(t.Context(), targets, jobs)
			if !errors.Is(err, errCoupledDestroyBlocked) {
				t.Fatalf("coupledDestroyError() err = %v, want errCoupledDestroyBlocked", err)
			}

			if len(pairs) != 1 || pairs[0].downstream != "gamma" || pairs[0].upstream != "alpha" {
				t.Fatalf("pairs = %+v, want gamma -> alpha", pairs)
			}

			pages := renderPlanResults(
				planCommentHeading,
				"a1b2c3d4",
				planConfig{},
				jobs,
				false,
				pairs,
			)
			if !strings.Contains(pages[0], "`gamma` depends on `alpha`") ||
				!strings.Contains(pages[0], "Split teardown into separate pull requests") {
				t.Fatalf("rendered plan missing coupled destroy warning:\n%s", pages[0])
			}
		},
	)

	t.Run(
		"allow-destroy label does not bypass coupled destroy gate in publishAndFinishPRPlans",
		func(t *testing.T) {
			var publishedComment string
			ghSrv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && strings.Contains(
						r.URL.Path,
						"/issues/42/labels",
					):
						_, _ = w.Write([]byte(`[{"name":"allow-destroy"}]`))
					case r.Method == http.MethodPost && strings.Contains(
						r.URL.Path,
						"/issues/42/comments",
					):
						body := make([]byte, r.ContentLength)
						_, _ = r.Body.Read(body)
						publishedComment = string(body)
						_, _ = w.Write([]byte(`{"id":99}`))
					default:
						_, _ = w.Write([]byte(`[]`))
					}
				}),
			)
			defer ghSrv.Close()

			// Serve step output from tkSrv directly.
			tkStepSrv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "/tfoutput/") {
						_, _ = w.Write([]byte("Plan: 0 to add, 0 to change, 1 to destroy.\n"))

						return
					}

					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(
						[]byte(
							`{"data":[{"type":"step","id":"99999999-9999-4000-8000-999999999999","attributes":{"name":"Plan","status":"completed","output":"http://` + r.Host + `/output"}}]}`,
						),
					)
				}),
			)
			defer tkStepSrv.Close()

			ghClient, err := newGitHubClient(
				func(key string) string {
					switch key {
					case githubAuthEnv:
						return "tok"
					case githubAPIURLEnv:
						return ghSrv.URL
					default:
						return ""
					}
				},
				"org/configs",
				ghSrv.Client(),
			)
			if err != nil {
				t.Fatal(err)
			}

			service := NewService(Dependencies{
				Environment: func(string) string { return "" },
				Token:       func(_ context.Context, _ string) (string, error) { return "tok", nil },
				HTTPClient:  tkStepSrv.Client(),
				WaitPlan:    func(_ context.Context) error { return nil },
			})

			jobs := []trackedJob{
				{
					workspaceName: "alpha",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "10",
					status:        reconcile.StatusCompleted,
				},
				{
					workspaceName: "beta",
					workspaceID:   submitTestBetaWSID,
					jobID:         "11",
					status:        reconcile.StatusCompleted,
				},
			}
			comment := &planComment{github: ghClient, prNumber: 42}
			cfg := planConfig{
				baseURL:      tkStepSrv.URL + "/api/v1",
				organization: submitTestOrgID,
			}

			err = service.publishAndFinishPRPlans(
				t.Context(),
				comment,
				cfg,
				"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				targets,
				jobs,
			)
			if !errors.Is(err, errCoupledDestroyBlocked) {
				t.Fatalf("publishAndFinishPRPlans() = %v, want errCoupledDestroyBlocked", err)
			}

			if !strings.Contains(publishedComment, "beta") ||
				!strings.Contains(publishedComment, "alpha") {
				t.Fatalf("published comment missing coupled workspaces: %s", publishedComment)
			}
		},
	)
}

func TestSubmitForbidsGitHubActionsRerun(t *testing.T) {
	service := NewService(Dependencies{
		Environment: func(key string) string {
			if key == githubRunAttemptEnv {
				return "2"
			}

			return ""
		},
	})

	err := service.Submit(
		t.Context(),
		"/nonexistent",
		"1111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222",
	)
	if !errors.Is(err, errRerunForbidden) {
		t.Fatalf("Submit() with GITHUB_RUN_ATTEMPT=2 = %v, want errRerunForbidden", err)
	}
}
