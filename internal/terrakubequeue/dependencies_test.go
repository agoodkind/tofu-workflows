package terrakubequeue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	depTestGammaWSID = "44444444-4444-4000-8000-444444444444"
	depTestGammaHCL  = "opentofu/gamma/main.tf"
	depTestApplyStep = "aaaaaaaa-aaaa-4000-8000-aaaaaaaaaaaa"
)

type depFakeJob struct {
	id             string
	workspaceID    string
	commitID       string
	comments       string
	overrideBranch string
	status         reconcile.Status
	applyOutput    string
}

type depFakeServer struct {
	mu               sync.Mutex
	jobs             []*depFakeJob
	nextID           int
	activeRuns       []string
	statuses         []recordedCommitStatus
	pendingSHAs      map[string]bool
	submitOrder      []string
	submitStatus     reconcile.Status
	submitStatusByWS map[string]reconcile.Status
}

func newDepFakeServer() *depFakeServer {
	return &depFakeServer{
		nextID:           100,
		pendingSHAs:      map[string]bool{},
		submitStatus:     reconcile.StatusCompleted,
		submitStatusByWS: map[string]reconcile.Status{},
	}
}

func (s *depFakeServer) addJob(
	wsID string,
	commitSHA string,
	status reconcile.Status,
	applyOutput string,
) string {
	return s.addJobWithMeta(wsID, commitSHA, jobCommentPrefix+commitSHA, "", status, applyOutput)
}

func (s *depFakeServer) addJobWithMeta(
	wsID string,
	commitSHA string,
	comments string,
	overrideBranch string,
	status reconcile.Status,
	applyOutput string,
) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	id := fmt.Sprintf("%d", s.nextID)
	s.jobs = append(
		s.jobs,
		&depFakeJob{
			id:             id,
			workspaceID:    wsID,
			commitID:       commitSHA,
			comments:       comments,
			overrideBranch: overrideBranch,
			status:         status,
			applyOutput:    applyOutput,
		},
	)

	return id
}

func (s *depFakeServer) setJobStatus(id string, status reconcile.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, job := range s.jobs {
		if job.id == id {
			job.status = status
		}
	}
}

func (s *depFakeServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		prefix := "/api/v1/organization/" + submitTestOrgID

		switch {
		case strings.HasPrefix(r.URL.Path, prefix+workspaceAPIPath):
			wsID := strings.TrimPrefix(r.URL.Path, prefix+workspaceAPIPath)
			_, _ = fmt.Fprintf(
				w,
				`{"data":{"type":"workspace","id":%q,"attributes":{"branch":"main","source":%q,"defaultTemplate":%q,"restrictApplyToConfiguredBranch":false}}}`,
				wsID,
				githubHTTPSOrigin+submitTestRepoName+".git",
				submitTestTemplateID,
			)

		case r.Method == http.MethodGet && r.URL.Path == prefix+jobAPIPath:
			filter := r.URL.Query().Get(jobFilterParameter)
			var wsID, comments string

			for _, part := range strings.Split(filter, ";") {
				if v, ok := strings.CutPrefix(part, "workspace.id=="); ok {
					wsID = v
				} else if v, ok := strings.CutPrefix(part, "comments=="); ok {
					comments = v
				}
			}

			var items []string

			for _, job := range s.jobs {
				if job.workspaceID != wsID {
					continue
				}

				if comments != "" && job.comments != comments {
					continue
				}

				items = append(
					items,
					fmt.Sprintf(
						`{"type":"job","id":%q,"attributes":{"comments":%q,"templateReference":%q,"status":%q,"commitId":%q,"overrideBranch":%q},"relationships":{"workspace":{"data":{"type":"workspace","id":%q}}}}`,
						job.id,
						job.comments,
						submitTestTemplateID,
						job.status,
						job.commitID,
						job.overrideBranch,
						wsID,
					),
				)
			}

			_, _ = fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(items, ","))

		case r.Method == http.MethodPost && r.URL.Path == prefix+jobAPIPath:
			raw, _ := io.ReadAll(r.Body)
			var payload envelope[resource]
			_ = json.Unmarshal(raw, &payload)
			s.nextID++
			id := fmt.Sprintf("%d", s.nextID)
			wsID := payload.Data.Relationships.Workspace.Data.ID
			status := s.submitStatus
			if override, ok := s.submitStatusByWS[wsID]; ok {
				status = override
			}

			job := &depFakeJob{
				id:          id,
				workspaceID: wsID,
				commitID:    payload.Data.Attributes.Commit,
				comments:    payload.Data.Attributes.Comments,
				status:      status,
			}
			s.jobs = append(s.jobs, job)
			s.submitOrder = append(s.submitOrder, wsID+":"+job.commitID)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(
				w,
				`{"data":{"type":"job","id":%q,"attributes":{"status":%q,"commitId":%q}}}`,
				id,
				job.status,
				job.commitID,
			)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, prefix+jobAPIPath+"/") &&
			strings.HasSuffix(r.URL.Path, "/step"):
			jobID := strings.TrimSuffix(
				strings.TrimPrefix(r.URL.Path, prefix+jobAPIPath+"/"),
				"/step",
			)
			status := string(reconcile.StatusCompleted)

			for _, job := range s.jobs {
				if job.id == jobID {
					status = string(job.status)
				}
			}

			_, _ = fmt.Fprintf(
				w,
				`{"data":[{"type":"step","id":%q,"attributes":{"name":"apply","status":%q}}]}`,
				depTestApplyStep,
				status,
			)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, prefix+jobAPIPath+"/"):
			jobID := strings.TrimPrefix(r.URL.Path, prefix+jobAPIPath+"/")

			for _, job := range s.jobs {
				if job.id == jobID {
					_, _ = fmt.Fprintf(
						w,
						`{"data":{"type":"job","id":%q,"attributes":{"status":%q,"commitId":%q}}}`,
						job.id,
						job.status,
						job.commitID,
					)

					return
				}
			}

			w.WriteHeader(http.StatusNotFound)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/tfoutput/v1/"):
			parts := strings.Split(r.URL.Path, "/")
			jobID := parts[6]

			for _, job := range s.jobs {
				if job.id == jobID {
					_, _ = w.Write([]byte(job.applyOutput))

					return
				}
			}

			w.WriteHeader(http.StatusNotFound)

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/runs"):
			var items []string

			for i, title := range s.activeRuns {
				items = append(
					items,
					fmt.Sprintf(`{"id":%d,"status":"in_progress","display_title":%q}`, i+10, title),
				)
			}

			_, _ = fmt.Fprintf(w, `{"workflow_runs":[%s]}`, strings.Join(items, ","))

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/status"):
			parts := strings.Split(r.URL.Path, "/commits/")
			sha := strings.TrimSuffix(parts[1], "/status")
			if s.pendingSHAs[sha] {
				_, _ = fmt.Fprintf(
					w,
					`{"statuses":[{"context":%q,"state":"pending"}]}`,
					commitStatusContext,
				)

				return
			}

			_, _ = w.Write([]byte(`{"statuses":[]}`))

		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/statuses/"):
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				State       string `json:"state"`
				Context     string `json:"context"`
				Description string `json:"description"`
				TargetURL   string `json:"target_url"`
			}
			_ = json.Unmarshal(raw, &body)
			parts := strings.Split(r.URL.Path, "/statuses/")
			s.statuses = append(
				s.statuses,
				recordedCommitStatus{
					sha:         parts[1],
					state:       body.State,
					context:     body.Context,
					description: body.Description,
					targetURL:   body.TargetURL,
				},
			)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func createDependencyRepo(
	t *testing.T,
	betaDeps []string,
) (string, string, string) {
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
						DependsOn:   nonNilSlice(betaDeps),
					},
					{
						Name:        "gamma",
						Root:        "opentofu/gamma",
						WorkspaceID: depTestGammaWSID,
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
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
			depTestGammaHCL:        `resource "null_resource" "gamma" {}` + "\n",
		},
		"initial enrollment",
	)

	if err := repo.Storer.SetReference(
		plumbing.NewHashReference(originMain, plumbing.NewHash(initSHA)),
	); err != nil {
		t.Fatalf("set origin/main: %v", err)
	}

	return dir, initSHA, submitTestAlphaWSID
}

func nonNilSlice(values []string) []string {
	if values == nil {
		return []string{}
	}

	return values
}

func addRepoCommit(t *testing.T, dir string, files map[string]string, message string) string {
	t.Helper()

	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}

	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}

		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}

		if _, err := wt.Add(rel); err != nil {
			t.Fatalf("add %s: %v", rel, err)
		}
	}

	hash, err := wt.Commit(
		message,
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Test User",
				Email: "test@example.com",
				When:  time.Now(),
			},
		},
	)
	if err != nil {
		t.Fatalf("commit %s: %v", message, err)
	}

	if err := repo.Storer.SetReference(plumbing.NewHashReference(originMain, hash)); err != nil {
		t.Fatalf("advance origin/main: %v", err)
	}

	return hash.String()
}

func headSHAOf(t *testing.T, dir string) string {
	t.Helper()

	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}

	ref, err := repo.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}

	return ref.Hash().String()
}

func firstParentOf(t *testing.T, dir, sha string) string {
	t.Helper()

	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}

	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		t.Fatalf("commit %s: %v", sha, err)
	}

	parent, err := commit.Parent(0)
	if err != nil {
		t.Fatalf("parent of %s: %v", sha, err)
	}

	return parent.Hash.String()
}

func newDepTestService(
	serverURL string,
	httpClient *http.Client,
	wait func(context.Context) error,
) Service {
	env := map[string]string{
		apiURLEnv:           "https://api.example.test/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		githubRepositoryEnv: submitTestRepoName,
		githubAPIURLEnv:     serverURL,
		githubAuthEnv:       "gh-token",
		commitStatusEnv:     "true",
		githubServerURLEnv:  "https://github.com",
		githubRunIDEnv:      "77",
	}

	return NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(_ context.Context, _ string) (string, error) { return submitTestOIDCToken, nil },
		HTTPClient:  rewriteHostClient(serverURL, httpClient),
		Wait:        wait,
	})
}

func rewriteHostClient(targetBase string, base *http.Client) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			if cloned.URL.Host == "api.example.test" {
				parsed, err := http.NewRequestWithContext(
					req.Context(),
					req.Method,
					targetBase+cloned.URL.RequestURI(),
					req.Body,
				)
				if err != nil {
					return nil, err
				}

				parsed.Header = cloned.Header.Clone()

				return base.Transport.RoundTrip(parsed)
			}

			return base.Transport.RoundTrip(cloned)
		}),
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestSubmitWaitsForActiveUpstreamAndThenSubmits(t *testing.T) {
	dir, _, _ := createDependencyRepo(t, []string{"alpha"})
	commitA := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
		},
		"update alpha",
	)
	commitB := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestBetaRootHCL: `resource "null_resource" "beta" { triggers = { v = 1 } }` + "\n",
		},
		"update beta",
	)

	fake := newDepFakeServer()
	fake.activeRuns = []string{"Terrakube apply " + commitA}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	polls := 0
	var jobA string
	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error {
			polls++
			if polls == 1 {
				fake.mu.Lock()
				fake.activeRuns = nil
				fake.mu.Unlock()
				jobA = fake.addJob(submitTestAlphaWSID, commitA, reconcile.StatusRunning, "")
			} else if polls == 2 {
				fake.setJobStatus(jobA, reconcile.StatusCompleted)
			}

			return nil
		},
	)

	if err := service.Submit(t.Context(), dir, commitA, commitB); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if polls != 2 {
		t.Fatalf("expected 2 wait polls, got %d", polls)
	}

	wantSubmitted := []string{submitTestBetaWSID + ":" + commitB}
	if !reflect.DeepEqual(fake.submitOrder, wantSubmitted) {
		t.Fatalf("submitted = %v, want %v", fake.submitOrder, wantSubmitted)
	}

	last := fake.statuses[len(fake.statuses)-1]
	if last.sha != commitB || last.state != commitStatusSuccess {
		t.Fatalf("final status = %+v, want success on %s", last, commitB)
	}
}

func TestMissingApplyIdentifiesFailedAncestor(t *testing.T) {
	dir, _, _ := createDependencyRepo(t, []string{"alpha"})
	catalog, err := os.ReadFile(filepath.Join(dir, registryPath))
	if err != nil {
		t.Fatal(err)
	}

	var enrollment registry
	if err := json.Unmarshal(catalog, &enrollment); err != nil {
		t.Fatal(err)
	}

	enrollment.Apps[0].Deployments[2].DependsOn = []string{"beta"}
	raw, err := json.Marshal(enrollment)
	if err != nil {
		t.Fatal(err)
	}

	parent := addRepoCommit(
		t,
		dir,
		map[string]string{
			registryPath:           string(raw),
			submitTestAlphaRootHCL: "locals { version = 2 }",
			submitTestBetaRootHCL:  "locals { version = 2 }",
		},
		"update host and cluster",
	)
	head := addRepoCommit(
		t,
		dir,
		map[string]string{depTestGammaHCL: "locals { version = 2 }"},
		"update service",
	)
	fake := newDepFakeServer()
	id := fake.addJob(submitTestAlphaWSID, parent, reconcile.StatusFailed, "provider stopped")
	server := httptest.NewServer(fake.handler())
	defer server.Close()

	service := newDepTestService(
		server.URL,
		server.Client(),
		func(context.Context) error { return nil },
	)
	err = service.Submit(t.Context(), dir, parent, head)
	if !errors.Is(err, errUpstreamBlocked) ||
		!strings.Contains(err.Error(), "gamma waits for beta, which waits for alpha. Run #"+id) {
		t.Fatalf("missing cause of blocked service: %v", err)
	}

	if len(fake.submitOrder) != 0 {
		t.Fatalf("unexpected submissions: %v", fake.submitOrder)
	}
}

func TestSubmitBlocksAfterUpstreamFailureAndUnblocksAfterFixForward(t *testing.T) {
	dir, _, _ := createDependencyRepo(t, []string{"alpha"})
	commitA := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
		},
		"break alpha",
	)
	commitB := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestBetaRootHCL: `resource "null_resource" "beta" { triggers = { v = 1 } }` + "\n",
		},
		"update beta",
	)

	fake := newDepFakeServer()
	failedID := fake.addJob(submitTestAlphaWSID, commitA, reconcile.StatusFailed, "plan error")
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error { return nil },
	)
	err := service.Submit(t.Context(), dir, commitA, commitB)
	if !errors.Is(err, errUpstreamBlocked) {
		t.Fatalf("expected errUpstreamBlocked, got %v", err)
	}

	for _, want := range []string{"beta waits for alpha", "Run #" + failedID, "latest main commit"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %q in %v", want, err)
		}
	}

	if len(fake.submitOrder) != 0 {
		t.Fatalf("expected zero submitted jobs while blocked, got %v", fake.submitOrder)
	}

	last := fake.statuses[len(fake.statuses)-1]
	if last.sha != commitB || last.state != commitStatusFailure {
		t.Fatalf("blocked status = %+v, want failure", last)
	}

	// Unrelated gamma commit still runs while alpha is broken.
	commitGamma := addRepoCommit(
		t,
		dir,
		map[string]string{
			depTestGammaHCL: `resource "null_resource" "gamma" { triggers = { v = 1 } }` + "\n",
		},
		"update gamma",
	)
	if err := service.Submit(t.Context(), dir, commitB, commitGamma); err != nil {
		t.Fatalf("unrelated gamma should not block: %v", err)
	}

	// Fix-forward commit on alpha succeeds; manual rerun of commit B now unblocks.
	commitFix := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 2 } }` + "\n",
		},
		"fix alpha",
	)
	fake.addJob(submitTestAlphaWSID, commitFix, reconcile.StatusCompleted, "")

	if err := service.Submit(t.Context(), dir, commitA, commitB); err != nil {
		t.Fatalf("rerun of commit B after fix-forward: %v", err)
	}

	wantSubmitted := []string{
		depTestGammaWSID + ":" + commitGamma,
		submitTestBetaWSID + ":" + commitB,
	}
	if !reflect.DeepEqual(fake.submitOrder, wantSubmitted) {
		t.Fatalf("submitted = %v, want %v", fake.submitOrder, wantSubmitted)
	}
}

func TestSubmitRunsIntraCommitDependenciesInTopologicalWaves(t *testing.T) {
	dir, initSHA, _ := createDependencyRepo(t, []string{"alpha"})
	commitBoth := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
			submitTestBetaRootHCL:  `resource "null_resource" "beta" { triggers = { v = 1 } }` + "\n",
		},
		"change alpha and beta together",
	)

	fake := newDepFakeServer()
	fake.submitStatus = reconcile.StatusRunning
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error {
			fake.mu.Lock()
			for _, job := range fake.jobs {
				if job.status == reconcile.StatusRunning {
					job.status = reconcile.StatusCompleted
				}
			}

			fake.mu.Unlock()

			return nil
		},
	)

	if err := service.Submit(t.Context(), dir, initSHA, commitBoth); err != nil {
		t.Fatalf("Submit waves: %v", err)
	}

	wantOrder := []string{
		submitTestAlphaWSID + ":" + commitBoth,
		submitTestBetaWSID + ":" + commitBoth,
	}
	if !reflect.DeepEqual(fake.submitOrder, wantOrder) {
		t.Fatalf("wave submit order = %v, want %v", fake.submitOrder, wantOrder)
	}
}

func TestSubmitBlocksSameWorkspaceAfterStateWriteFailure(t *testing.T) {
	dir, _, _ := createDependencyRepo(t, nil)
	commitA := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
		},
		"alpha v1",
	)
	commitB := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 2 } }` + "\n",
		},
		"alpha v2",
	)

	fake := newDepFakeServer()
	fake.addJob(
		submitTestAlphaWSID,
		commitA,
		reconcile.StatusFailed,
		"Error: Failed to save state\nError saving state: HTTP error: 403\n",
	)
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error { return nil },
	)
	err := service.Submit(t.Context(), dir, commitA, commitB)
	if !errors.Is(err, errStateBlocked) {
		t.Fatalf("expected errStateBlocked, got %v", err)
	}

	if len(fake.submitOrder) != 0 {
		t.Fatalf("expected zero submitted jobs after state failure, got %v", fake.submitOrder)
	}
}

func TestSubmitAllowsSameWorkspaceFixForwardAfterNormalFailure(t *testing.T) {
	dir, _, _ := createDependencyRepo(t, nil)
	commitA := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
		},
		"alpha broken",
	)
	commitB := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 2 } }` + "\n",
		},
		"alpha fixed",
	)

	fake := newDepFakeServer()
	fake.addJob(submitTestAlphaWSID, commitA, reconcile.StatusFailed, "Error: syntax error\n")
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error { return nil },
	)
	if err := service.Submit(t.Context(), dir, commitA, commitB); err != nil {
		t.Fatalf("expected fix-forward apply to succeed, got %v", err)
	}

	wantSubmitted := []string{submitTestAlphaWSID + ":" + commitB}
	if !reflect.DeepEqual(fake.submitOrder, wantSubmitted) {
		t.Fatalf("submitted = %v, want %v", fake.submitOrder, wantSubmitted)
	}
}

func TestSubmitWaitsForActiveSameWorkspacePriorCommit(t *testing.T) {
	dir, _, _ := createDependencyRepo(t, nil)
	commitA := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
		},
		"alpha v1",
	)
	commitB := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 2 } }` + "\n",
		},
		"alpha v2",
	)

	fake := newDepFakeServer()
	jobA := fake.addJob(submitTestAlphaWSID, commitA, reconcile.StatusRunning, "")
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	polls := 0
	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error {
			polls++
			if polls == 1 {
				fake.setJobStatus(jobA, reconcile.StatusCompleted)
			}

			return nil
		},
	)

	if err := service.Submit(t.Context(), dir, commitA, commitB); err != nil {
		t.Fatalf("Submit after same-workspace wait: %v", err)
	}

	if polls != 1 {
		t.Fatalf("expected 1 wait poll, got %d", polls)
	}

	wantSubmitted := []string{submitTestAlphaWSID + ":" + commitB}
	if !reflect.DeepEqual(fake.submitOrder, wantSubmitted) {
		t.Fatalf("submitted = %v, want %v", fake.submitOrder, wantSubmitted)
	}
}

func TestSubmitStopsBeforeSecondWaveWhenFirstWaveFails(t *testing.T) {
	dir, initSHA, _ := createDependencyRepo(t, []string{"alpha"})
	commitBoth := addRepoCommit(
		t,
		dir,
		map[string]string{
			submitTestAlphaRootHCL: `resource "null_resource" "alpha" { triggers = { v = 1 } }` + "\n",
			submitTestBetaRootHCL:  `resource "null_resource" "beta" { triggers = { v = 1 } }` + "\n",
		},
		"change alpha and beta together",
	)

	fake := newDepFakeServer()
	fake.submitStatus = reconcile.StatusFailed
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	service := newDepTestService(
		srv.URL,
		srv.Client(),
		func(_ context.Context) error { return nil },
	)
	err := service.Submit(t.Context(), dir, initSHA, commitBoth)
	if !errors.Is(err, errTerrakubeRunFailed) {
		t.Fatalf("expected errTerrakubeRunFailed, got %v", err)
	}

	wantOrder := []string{submitTestAlphaWSID + ":" + commitBoth}
	if !reflect.DeepEqual(fake.submitOrder, wantOrder) {
		t.Fatalf("expected beta wave to skip after alpha failed, got %v", fake.submitOrder)
	}
}
