package terrakubequeue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	testPlanTemplateID    = "d368ca55-c3bc-4bc8-a190-30562166bf86"
	testDashboardURL      = "https://dashboard.terrakube.invalid"
	testGitHubToken       = "ghs_test_token"
	testPlanStepUUID      = "aaaaaaaa-aaaa-4000-8000-aaaaaaaaaaaa"
	testApplyStepUUID     = "bbbbbbbb-bbbb-4000-8000-bbbbbbbbbbbb"
	testPlanOIDCToken     = "oidc-plan-token"
	testDeployOIDCToken   = "oidc-deploy-token"
	testPRFeatureBranch   = "feat/update-workspaces"
	testPRNumber          = 42
	testMaxCommentCeiling = 60000
)

type mockTerrakubeJob struct {
	id             string
	workspaceID    string
	comments       string
	templateID     string
	overrideBranch string
	commitID       string
	statuses       []reconcile.Status
	pollIndex      int
	steps          []jobStep
	stepOutputs    map[string]string
	onPoll         func(*mockTerrakubeJob)
}

func (job *mockTerrakubeJob) currentStatus() reconcile.Status {
	if len(job.statuses) == 0 {
		return reconcile.StatusCompleted
	}

	if job.pollIndex >= len(job.statuses) {
		return job.statuses[len(job.statuses)-1]
	}

	return job.statuses[job.pollIndex]
}

type mockTerrakubeHTTP struct {
	mu           sync.Mutex
	orgID        string
	expectedAuth string
	jobs         map[string]*mockTerrakubeJob
	nextJobID    int
	discarded    []string
	submitted    []*mockTerrakubeJob
	requestCount int
	onSubmit     func(*mockTerrakubeJob)
}

func newMockTerrakubeHTTP(expectedAuth string) *mockTerrakubeHTTP {
	return &mockTerrakubeHTTP{
		orgID:        submitTestOrgID,
		expectedAuth: expectedAuth,
		jobs:         map[string]*mockTerrakubeJob{},
		nextJobID:    300,
	}
}

func (mock *mockTerrakubeHTTP) addJob(job *mockTerrakubeJob) {
	mock.mu.Lock()
	defer mock.mu.Unlock()
	mock.jobs[job.id] = job
}

func (mock *mockTerrakubeHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mock.mu.Lock()
	defer mock.mu.Unlock()

	mock.requestCount++

	if r.Header.Get(authorizationHeader) != bearerPrefix+mock.expectedAuth {
		http.Error(w, `{"errors":[{"detail":"unauthorized"}]}`, http.StatusUnauthorized)

		return
	}

	if strings.HasPrefix(r.URL.Path, "/remote/tfe/v2/runs/run-") &&
		strings.HasSuffix(r.URL.Path, "/actions/discard") && r.Method == http.MethodPost {
		trimmed := strings.TrimPrefix(r.URL.Path, "/remote/tfe/v2/runs/run-")
		jobID := strings.TrimSuffix(trimmed, "/actions/discard")
		mock.discarded = append(mock.discarded, jobID)
		if job, ok := mock.jobs[jobID]; ok {
			job.statuses = []reconcile.Status{reconcile.StatusCancelled}
			job.pollIndex = 0
		}

		w.WriteHeader(http.StatusAccepted)

		return
	}

	outputPrefix := fmt.Sprintf("/tfoutput/v1/organization/%s/job/", mock.orgID)
	if strings.HasPrefix(r.URL.Path, outputPrefix) && r.Method == http.MethodGet {
		rest := strings.TrimPrefix(r.URL.Path, outputPrefix)
		parts := strings.Split(rest, "/step/")
		if len(parts) != 2 {
			http.NotFound(w, r)

			return
		}

		job, ok := mock.jobs[parts[0]]
		if !ok {
			http.NotFound(w, r)

			return
		}

		text, ok := job.stepOutputs[parts[1]]
		if !ok {
			http.NotFound(w, r)

			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, text)

		return
	}

	apiPrefix := "/api/v1/organization/" + mock.orgID
	if !strings.HasPrefix(r.URL.Path, apiPrefix) {
		http.NotFound(w, r)

		return
	}

	subPath := strings.TrimPrefix(r.URL.Path, apiPrefix)

	if r.Method == http.MethodGet && strings.HasPrefix(subPath, workspaceAPIPath) {
		wsID := strings.TrimPrefix(subPath, workspaceAPIPath)
		body := fmt.Sprintf(
			`{"data":{"type":"workspace","id":%q,"attributes":{"branch":"main","source":%q,"defaultTemplate":%q,"restrictApplyToConfiguredBranch":false}}}`,
			wsID,
			expectedTestOrigin+".git",
			submitTestTemplateID,
		)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)

		return
	}

	if r.Method == http.MethodGet && subPath == jobAPIPath {
		filter := r.URL.Query().Get(jobFilterParameter)
		parts := strings.Split(filter, ";")
		var wantWS, wantComment, wantTemplate string

		for _, part := range parts {
			if v, ok := strings.CutPrefix(part, "workspace.id=="); ok {
				wantWS = v
			} else if v, ok := strings.CutPrefix(part, "comments=="); ok {
				wantComment = v
			} else if v, ok := strings.CutPrefix(part, "templateReference=="); ok {
				wantTemplate = v
			}
		}

		var records []resource

		for _, job := range mock.jobs {
			if job.workspaceID == wantWS && job.comments == wantComment &&
				job.templateID == wantTemplate {
				records = append(records, jobResource(job))
			}
		}

		_ = json.NewEncoder(w).Encode(envelope[[]resource]{Data: records})

		return
	}

	if r.Method == http.MethodPost && subPath == jobAPIPath {
		var payload envelope[resource]
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		mock.nextJobID++
		jobID := fmt.Sprintf("%d", mock.nextJobID)
		job := &mockTerrakubeJob{
			id:             jobID,
			workspaceID:    payload.Data.Relationships.Workspace.Data.ID,
			comments:       payload.Data.Attributes.Comments,
			templateID:     payload.Data.Attributes.Template,
			overrideBranch: payload.Data.Attributes.OverrideBranch,
			commitID:       payload.Data.Attributes.Commit,
			statuses:       []reconcile.Status{reconcile.StatusPending, reconcile.StatusCompleted},
			steps: []jobStep{
				{ID: testPlanStepUUID, Name: "Plan", Status: "completed"},
			},
			stepOutputs: map[string]string{
				testPlanStepUUID: "No changes.",
			},
		}
		if mock.onSubmit != nil {
			mock.onSubmit(job)
		}

		mock.jobs[jobID] = job
		mock.submitted = append(mock.submitted, job)

		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(envelope[resource]{Data: jobResource(job)})

		return
	}

	if r.Method == http.MethodGet && strings.HasPrefix(subPath, jobAPIPath+"/") {
		rest := strings.TrimPrefix(subPath, jobAPIPath+"/")
		if jobID, isSteps := strings.CutSuffix(rest, "/step"); isSteps {
			job, ok := mock.jobs[jobID]
			if !ok {
				http.NotFound(w, r)

				return
			}

			var records []resource

			for _, step := range job.steps {
				var rec resource
				rec.Type = stepType
				rec.ID = step.ID
				rec.Attributes.Name = step.Name
				rec.Attributes.Status = reconcile.Status(step.Status)
				rec.Attributes.Output = step.Output
				records = append(records, rec)
			}

			_ = json.NewEncoder(w).Encode(envelope[[]resource]{Data: records})

			return
		}

		job, ok := mock.jobs[rest]
		if !ok {
			http.NotFound(w, r)

			return
		}

		if job.pollIndex < len(job.statuses)-1 {
			job.pollIndex++
		}

		if job.onPoll != nil {
			job.onPoll(job)
		}

		_ = json.NewEncoder(w).Encode(envelope[resource]{Data: jobResource(job)})

		return
	}

	http.NotFound(w, r)
}

func jobResource(job *mockTerrakubeJob) resource {
	var rec resource
	rec.Type = jobType
	rec.ID = job.id
	rec.Attributes = attributes{
		Comments:       job.comments,
		Template:       job.templateID,
		Status:         job.currentStatus(),
		Commit:         job.commitID,
		OverrideBranch: job.overrideBranch,
	}
	rec.Relationships.Workspace.Data = identifier{Type: workspaceType, ID: job.workspaceID}

	return rec
}

type mockGitHubComment struct {
	ID   int64             `json:"id"`
	Body string            `json:"body"`
	User map[string]string `json:"user,omitempty"`
}

type mockGitHubCommentPayload struct {
	Body string `json:"body"`
}

type mockGitHubPull struct {
	Number         int     `json:"number"`
	State          string  `json:"state"`
	MergedAt       *string `json:"merged_at"`
	MergeCommitSHA string  `json:"merge_commit_sha"`
}

type mockGitHubHTTP struct {
	mu              sync.Mutex
	comments        []mockGitHubComment
	commentPages    map[string][]mockGitHubComment
	commentBodies   []string
	nextCommentID   int64
	pullsBySHA      map[string][]mockGitHubPull
	postCount       int
	patchCount      int
	listCommentsReq int
	labels          []string
}

func newMockGitHubHTTP() *mockGitHubHTTP {
	return &mockGitHubHTTP{
		nextCommentID: 1000,
		pullsBySHA:    map[string][]mockGitHubPull{},
	}
}

func (mock *mockGitHubHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mock.mu.Lock()
	defer mock.mu.Unlock()

	if r.Header.Get(authorizationHeader) != bearerPrefix+testGitHubToken ||
		r.Header.Get("X-Github-Api-Version") != "2022-11-28" {
		http.Error(w, "missing headers", http.StatusUnauthorized)

		return
	}

	repoPrefix := "/repos/" + submitTestRepoName
	if !strings.HasPrefix(r.URL.Path, repoPrefix) {
		http.NotFound(w, r)

		return
	}

	subPath := strings.TrimPrefix(r.URL.Path, repoPrefix)

	if r.Method == http.MethodGet && strings.HasPrefix(subPath, "/commits/") &&
		strings.HasSuffix(subPath, "/pulls") {
		sha := strings.TrimSuffix(strings.TrimPrefix(subPath, "/commits/"), "/pulls")
		pulls := mock.pullsBySHA[sha]
		if pulls == nil {
			pulls = []mockGitHubPull{}
		}

		_ = json.NewEncoder(w).Encode(pulls)

		return
	}

	if r.Method == http.MethodGet && strings.HasPrefix(subPath, "/issues/") &&
		strings.HasSuffix(subPath, "/labels") {
		labels := make([]map[string]string, 0, len(mock.labels))
		for _, name := range mock.labels {
			labels = append(labels, map[string]string{"name": name})
		}

		_ = json.NewEncoder(w).Encode(labels)

		return
	}

	if r.Method == http.MethodGet && strings.HasPrefix(subPath, "/issues/") &&
		strings.HasSuffix(subPath, "/comments") {
		mock.listCommentsReq++
		if mock.commentPages != nil {
			page := r.URL.Query().Get("page")
			if page == "" {
				page = "1"
			}

			if page == "1" {
				w.Header().Set(
					"Link",
					`<http://`+r.Host+r.URL.Path+`?page=2&per_page=100>; rel="next"`,
				)
			}

			comments := mock.commentPages[page]
			if comments == nil {
				comments = []mockGitHubComment{}
			}

			_ = json.NewEncoder(w).Encode(comments)

			return
		}

		comments := mock.comments
		if comments == nil {
			comments = []mockGitHubComment{}
		}

		_ = json.NewEncoder(w).Encode(comments)

		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(subPath, "/issues/") &&
		strings.HasSuffix(subPath, "/comments") {
		var payload mockGitHubCommentPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		mock.postCount++
		mock.nextCommentID++
		created := mockGitHubComment{
			ID:   mock.nextCommentID,
			Body: payload.Body,
			User: map[string]string{"login": actionsBot},
		}
		mock.comments = append(mock.comments, created)
		mock.commentBodies = append(mock.commentBodies, payload.Body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(created)

		return
	}

	if r.Method == http.MethodGet || r.Method == http.MethodDelete {
		mock.readOrDeleteComment(w, r, subPath)

		return
	}

	if r.Method == http.MethodPatch && strings.HasPrefix(subPath, "/issues/comments/") {
		var payload mockGitHubCommentPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		mock.patchCount++
		idStr := strings.TrimPrefix(subPath, "/issues/comments/")

		for i := range mock.comments {
			if fmt.Sprintf("%d", mock.comments[i].ID) == idStr {
				mock.comments[i].Body = payload.Body
				mock.commentBodies = append(mock.commentBodies, payload.Body)
				_ = json.NewEncoder(w).Encode(mock.comments[i])

				return
			}
		}

		http.NotFound(w, r)

		return
	}

	http.NotFound(w, r)
}

func (mock *mockGitHubHTTP) readOrDeleteComment(
	w http.ResponseWriter,
	r *http.Request,
	path string,
) {
	for i, comment := range mock.comments {
		if path != fmt.Sprintf("/issues/comments/%d", comment.ID) {
			continue
		}

		if r.Method == http.MethodDelete {
			mock.comments = slices.Delete(mock.comments, i, i+1)
			w.WriteHeader(http.StatusNoContent)

			return
		}

		_ = json.NewEncoder(w).Encode(comment)

		return
	}

	http.NotFound(w, r)
}

func commitBranchChanges(
	t *testing.T,
	fixture submitFixture,
	branchName string,
	create bool,
	files map[string]string,
	removePaths []string,
	message string,
) string {
	t.Helper()

	if err := fixture.worktree.Checkout(&git.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(branchName),
		Create: create,
	}); err != nil {
		t.Fatal(err)
	}

	for _, rel := range removePaths {
		if err := os.RemoveAll(filepath.Join(fixture.local, rel)); err != nil {
			t.Fatal(err)
		}
	}

	for rel, content := range files {
		full := filepath.Join(fixture.local, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := fixture.worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}

	hash, err := fixture.worktree.Commit(
		message,
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Plan Test",
				Email: "plan@example.invalid",
				When:  time.Unix(0, 0),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	return hash.String()
}

func commitOnBranch(
	t *testing.T,
	fixture submitFixture,
	branchName string,
	create bool,
	files map[string]string,
	message string,
) string {
	t.Helper()

	return commitBranchChanges(t, fixture, branchName, create, files, nil, message)
}

func prepareTestComment(mock *mockGitHubHTTP, head string) string {
	owner := "<!-- terrakube-plan-run:42:1:" + head + " -->"
	mock.comments = []mockGitHubComment{
		{ID: 101, Body: planCommentMarker + "\n" + owner + "\n⏳ Preparing plan"},
	}

	return owner
}

func TestPlanZeroAffectedWithoutExistingCommentMakesNoTerrakubeOrPostCalls(t *testing.T) {
	fixture := createSubmitFixture(t)
	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestUnrelatedFile: "docs only change"},
		"Docs only PR",
	)

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	oidcCalls := 0
	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     ghServer.URL,
		apiURLEnv:           tkServer.URL + "/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		planTemplateIDEnv:   testPlanTemplateID,
	}

	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token: func(_ context.Context, _ string) (string, error) {
			oidcCalls++

			return testPlanOIDCToken, nil
		},
		HTTPClient: tkServer.Client(),
		WaitPlan:   func(context.Context) error { return nil },
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err != nil {
		t.Fatalf("plan docs-only PR: %v", err)
	}

	if tkMock.requestCount != 0 || oidcCalls != 0 {
		t.Fatalf("expected zero Terrakube/OIDC calls, got %d/%d", tkMock.requestCount, oidcCalls)
	}

	if ghMock.postCount != 0 || ghMock.patchCount != 0 {
		t.Fatalf(
			"expected zero comment writes, got post=%d patch=%d",
			ghMock.postCount,
			ghMock.patchCount,
		)
	}
}

func TestPlanReportsDeniedDiscard(t *testing.T) {
	fixture := createSubmitFixture(t)
	head := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestUnrelatedFile: "reverted edits"},
		"Revert changes",
	)
	queue := newMockTerrakubeHTTP(testPlanOIDCToken)
	queue.addJob(&mockTerrakubeJob{
		id:          "3874",
		workspaceID: submitTestAlphaWSID,
		comments:    "pr-42",
		templateID:  testPlanTemplateID,
		commitID:    fixture.alphaEdit,
		statuses:    []reconcile.Status{reconcile.StatusRunning},
	})
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/discard") {
				w.WriteHeader(http.StatusForbidden)

				return
			}

			queue.ServeHTTP(w, r)
		}),
	)
	defer server.Close()

	mock := newMockGitHubHTTP()
	github := httptest.NewServer(mock)
	defer github.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     github.URL,
		apiURLEnv:           server.URL + "/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		planTemplateIDEnv:   testPlanTemplateID,
		planCommentIDEnv:    "101",
		planOwnerEnv:        prepareTestComment(mock, head),
		planRunURLEnv:       "https://example.org/runs/42",
	}
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
		HTTPClient:  server.Client(),
	})
	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     head,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err == nil || !strings.Contains(err.Error(), "discard run 3874 returned 403 Forbidden") {
		t.Fatalf("expected discard failure, got %v", err)
	}

	body := mock.comments[0].Body
	if !strings.Contains(body, "    Error: plan PR #42 at "+head+": "+err.Error()) ||
		!strings.Contains(body, env[planRunURLEnv]) || strings.Contains(body, env[planOwnerEnv]) {
		t.Fatalf("unexpected failure comment:\n%s", body)
	}
}

func TestPlanErrorRetainsProgressAndProtectsFinalResults(t *testing.T) {
	const head = "51c5ee51d099c5e49764ef35d7256c49c4afe47b"
	const progress = "| workspace | completed |"

	mock := newMockGitHubHTTP()
	owner := prepareTestComment(mock, head)
	mock.comments[0].Body = planCommentMarker + "\n" + owner + "\n### Plan\n\n" + progress
	server := httptest.NewServer(mock)
	defer server.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     server.URL,
		planCommentIDEnv:    "101",
		planOwnerEnv:        owner,
		planRunURLEnv:       "https://github.com/agoodkind/configs/actions/runs/53026472143/attempts/1",
	}
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		HTTPClient:  server.Client(),
	})
	request := PlanRequest{PRNumber: 1711, Head: head}
	cause := errors.New(
		"cancel superseded PR plan job 3874 for kubernetes-tack-qa-suburban: " +
			"queue reconciliation failed: Terrakube discard run 3874 returned 403 Forbidden",
	)
	if err := service.reportPlanError(t.Context(), request, cause); err != nil {
		t.Fatal(err)
	}

	body := mock.comments[0].Body
	if !strings.Contains(body, "    Error: plan PR #1711 at "+head+": "+cause.Error()) ||
		!strings.Contains(body, progress) {
		t.Fatalf("missing error or workspace results:\n%s", body)
	}

	err := service.reportPlanError(t.Context(), request, cause)
	if !errors.Is(err, errPlanSuperseded) || mock.patchCount != 1 {
		t.Fatalf("final comment received %d updates, error %v", mock.patchCount, err)
	}
}

func TestPlanErrorLog(t *testing.T) {
	env := func(key string) string {
		if key == githubAuthEnv {
			return "example-credential"
		}

		return ""
	}
	log := planErrorLog("failure\nexample-credential\nAuthorization: Bearer private", env)
	if log != "    failure\n    [redacted]\n    [redacted]\n" {
		t.Fatalf("unexpected sanitized log: %q", log)
	}

	log = planErrorLog(strings.Repeat("x", maxPlanErrorBytes)+"end", env)
	if !strings.Contains(log, "Earlier output omitted") || !strings.HasSuffix(log, "end\n") {
		t.Fatal("expected the end of the error after truncation")
	}
}

func TestPreparedPlanWithoutChanges(t *testing.T) {
	fixture := createSubmitFixture(t)
	head := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestUnrelatedFile: "docs"},
		"Edit docs",
	)
	mock := newMockGitHubHTTP()
	owner := prepareTestComment(mock, head)
	server := httptest.NewServer(mock)
	defer server.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     server.URL,
		planOwnerEnv:        owner,
		planCommentIDEnv:    "101",
		planCommentNewEnv:   "true",
	}
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		HTTPClient:  server.Client(),
	})
	request := PlanRequest{
		Checkout: fixture.local,
		Base:     fixture.alphaEdit,
		Head:     head,
		Branch:   testPRFeatureBranch,
		PRNumber: testPRNumber,
	}
	if err := service.Plan(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	if mock.postCount != 0 || mock.patchCount != 1 ||
		!strings.Contains(mock.comments[0].Body, "zero enrolled workspaces") {
		t.Fatalf("expected an empty result on the preparation comment, got %v", mock.comments)
	}
}

func TestSupersededPlanCannotReplaceNewerProgress(t *testing.T) {
	mock := newMockGitHubHTTP()
	owner := prepareTestComment(mock, "abc")
	server := httptest.NewServer(mock)
	defer server.Close()
	env := map[string]string{
		githubAuthEnv:    testGitHubToken,
		githubAPIURLEnv:  server.URL,
		planOwnerEnv:     owner,
		planCommentIDEnv: "101",
	}
	getenv := func(key string) string { return env[key] }
	client, err := newGitHubClient(getenv, submitTestRepoName, server.Client())
	if err != nil {
		t.Fatal(err)
	}

	service := NewService(Dependencies{Environment: getenv})
	comment, err := service.findPlanComment(t.Context(), client, testPRNumber)
	if err != nil {
		t.Fatal(err)
	}

	mock.mu.Lock()
	prepareTestComment(mock, "def")
	mock.mu.Unlock()
	err = comment.publish(t.Context(), []string{"old result"})
	if !errors.Is(err, errPlanSuperseded) || mock.patchCount != 0 {
		t.Fatalf("superseded run wrote %d updates, error %v", mock.patchCount, err)
	}
}

func TestPlanZeroAffectedWithPriorCommentCancelsSupersededAndUpdatesComment(t *testing.T) {
	fixture := createSubmitFixture(t)
	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestUnrelatedFile: "reverted opentofu edits"},
		"Docs only after revert",
	)

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	// Superseded active job on alpha for this PR -> must be cancelled.
	tkMock.addJob(&mockTerrakubeJob{
		id:          "101",
		workspaceID: submitTestAlphaWSID,
		comments:    "pr-42",
		templateID:  testPlanTemplateID,
		commitID:    fixture.alphaEdit,
		statuses:    []reconcile.Status{reconcile.StatusRunning},
	})
	// Active job for another PR -> must NOT be cancelled.
	tkMock.addJob(&mockTerrakubeJob{
		id:          "102",
		workspaceID: submitTestAlphaWSID,
		comments:    "pr-99",
		templateID:  testPlanTemplateID,
		commitID:    fixture.alphaEdit,
		statuses:    []reconcile.Status{reconcile.StatusRunning},
	})
	// Active main apply job -> must NOT be cancelled.
	tkMock.addJob(&mockTerrakubeJob{
		id:          "103",
		workspaceID: submitTestAlphaWSID,
		comments:    jobCommentPrefix + fixture.alphaEdit,
		templateID:  submitTestTemplateID,
		commitID:    fixture.alphaEdit,
		statuses:    []reconcile.Status{reconcile.StatusRunning},
	})

	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghMock.comments = []mockGitHubComment{
		{ID: 55, Body: planCommentMarker + "\nOld plan output"},
	}
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     ghServer.URL,
		apiURLEnv:           tkServer.URL + "/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		planTemplateIDEnv:   testPlanTemplateID,
	}

	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token: func(_ context.Context, audience string) (string, error) {
			if audience != planAudience {
				return "", fmt.Errorf("unexpected audience %s", audience)
			}

			return testPlanOIDCToken, nil
		},
		HTTPClient: tkServer.Client(),
		WaitPlan:   func(context.Context) error { return nil },
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err != nil {
		t.Fatalf("plan reverted PR: %v", err)
	}

	if !slices.Equal(tkMock.discarded, []string{"101"}) {
		t.Fatalf("discarded jobs = %v, want [101]", tkMock.discarded)
	}

	if len(tkMock.submitted) != 0 {
		t.Fatalf("expected zero submitted jobs, got %d", len(tkMock.submitted))
	}

	if ghMock.patchCount != 1 || ghMock.postCount != 0 {
		t.Fatalf(
			"expected 1 comment patch and 0 posts, got patch=%d post=%d",
			ghMock.patchCount,
			ghMock.postCount,
		)
	}

	updated := ghMock.comments[0].Body
	if !strings.Contains(updated, planCommentMarker) ||
		!strings.Contains(updated, prHead[:7]) ||
		!strings.Contains(updated, "zero enrolled workspaces") {
		t.Fatalf("unexpected updated comment:\n%s", updated)
	}
}

func TestPlanCancelsSupersededReusesMatchingUsesMergeBaseAndRendersCleanDiff(t *testing.T) {
	fixture := createSubmitFixture(t)
	// Branch PR off fixture.betaEdit, edit ONLY alpha.
	if err := fixture.worktree.Checkout(&git.CheckoutOptions{
		Hash: plumbing.NewHash(fixture.betaEdit),
	}); err != nil {
		t.Fatal(err)
	}

	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestAlphaRootHCL: `locals { tag = "pr-change" }`},
		"PR edits alpha",
	)
	// Advance main on beta AFTER the PR branched off, so MergeBase(mainTip, prHead) == betaEdit
	// and beta is NOT considered affected by the PR!
	mainTip := commitOnBranch(
		t,
		fixture,
		"main",
		false,
		map[string]string{submitTestBetaRootHCL: `locals { version = 999 }`},
		"Main moves forward on beta",
	)
	if err := fixture.origin.PushContext(
		t.Context(),
		&git.PushOptions{RefSpecs: []config.RefSpec{submitTestMainRef}},
	); err != nil {
		t.Fatal(err)
	}

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	// Superseded active job on beta from an earlier PR commit -> must be cancelled.
	tkMock.addJob(&mockTerrakubeJob{
		id:          "201",
		workspaceID: submitTestBetaWSID,
		comments:    "pr-42",
		templateID:  testPlanTemplateID,
		commitID:    fixture.betaEdit,
		statuses:    []reconcile.Status{reconcile.StatusQueue},
	})
	// Cancelled job for current headSHA on alpha -> must NOT be reused, fresh job submitted.
	tkMock.addJob(&mockTerrakubeJob{
		id:          "202",
		workspaceID: submitTestAlphaWSID,
		comments:    "pr-42",
		templateID:  testPlanTemplateID,
		commitID:    prHead,
		statuses:    []reconcile.Status{reconcile.StatusCancelled},
	})
	tkMock.onSubmit = func(job *mockTerrakubeJob) {
		job.statuses = []reconcile.Status{
			reconcile.StatusPending,
			reconcile.StatusRunning,
			reconcile.StatusCompleted,
		}
		job.stepOutputs = map[string]string{
			testPlanStepUUID: "\x1b[32mInitializing the backend...\x1b[0m\n" +
				"Refreshing state...\n" +
				"\x1b[1mOpenTofu will perform the following actions:\x1b[0m\n" +
				"  + resource \"null_resource\" \"alpha\" {}\n" +
				"\x1b[32mPlan: 1 to add, 0 to change, 0 to destroy.\x1b[0m\n",
		}
	}

	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     ghServer.URL,
		apiURLEnv:           tkServer.URL + "/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		planTemplateIDEnv:   testPlanTemplateID,
		dashboardURLEnv:     testDashboardURL,
	}

	waitCalls := 0
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token: func(_ context.Context, audience string) (string, error) {
			if audience != planAudience {
				return "", fmt.Errorf("unexpected audience %s", audience)
			}

			return testPlanOIDCToken, nil
		},
		HTTPClient: tkServer.Client(),
		WaitPlan: func(context.Context) error {
			waitCalls++

			return nil
		},
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     mainTip,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err != nil {
		t.Fatalf("plan PR: %v", err)
	}

	if !slices.Equal(tkMock.discarded, []string{"201"}) {
		t.Fatalf("discarded = %v, want [201]", tkMock.discarded)
	}

	if len(tkMock.submitted) != 1 {
		t.Fatalf("submitted count = %d, want 1", len(tkMock.submitted))
	}

	sub := tkMock.submitted[0]
	if sub.workspaceID != submitTestAlphaWSID || sub.overrideBranch != testPRFeatureBranch ||
		sub.commitID != prHead || sub.comments != "pr-42" || sub.templateID != testPlanTemplateID {
		t.Fatalf("unexpected submitted plan job: %+v", sub)
	}

	if waitCalls < 2 {
		t.Fatalf("expected at least 2 poll waits, got %d", waitCalls)
	}

	if ghMock.postCount != 1 || ghMock.patchCount != 2 {
		t.Fatalf(
			"expected 1 post + 2 patches, got post=%d patch=%d",
			ghMock.postCount,
			ghMock.patchCount,
		)
	}

	finalBody := ghMock.comments[0].Body

	for _, want := range []string{
		planCommentMarker,
		"### 🔍 Terrakube Plan (PR) (`" + prHead[:7] + "`)",
		"<tr><th>Workspace</th><th>Changes</th><th>Run</th></tr>",
		"</table>\n\n<details><summary><code>alpha</code></summary>\n\n<a href=\"",
		`</td><td valign="top">🟢 +1</td>`,
		testDashboardURL + "/organizations/" + submitTestOrgID + "/workspaces/" + submitTestAlphaWSID + "/runs/" + sub.id,
		`+   resource "null_resource" "alpha" {}`,
	} {
		if !strings.Contains(finalBody, want) {
			t.Fatalf("final comment missing %q:\n%s", want, finalBody)
		}
	}

	for _, unwanted := range []string{
		"\x1b[",
		"Initializing the backend",
		"Refreshing state",
		"OpenTofu will perform the following actions:",
		"Plan: 1 to add",
		"<code>beta</code>",
	} {
		if strings.Contains(finalBody, unwanted) {
			t.Fatalf("final comment unexpectedly contains %q:\n%s", unwanted, finalBody)
		}
	}
}

func TestPlanReusesExistingActiveJobForHeadCommit(t *testing.T) {
	fixture := createSubmitFixture(t)
	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestAlphaRootHCL: `locals { tag = "reuse-test" }`},
		"PR edits alpha",
	)

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	tkMock.addJob(&mockTerrakubeJob{
		id:          "405",
		workspaceID: submitTestAlphaWSID,
		comments:    "pr-42",
		templateID:  testPlanTemplateID,
		commitID:    prHead,
		statuses:    []reconcile.Status{reconcile.StatusNoChanges},
		steps:       []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: "completed"}},
		stepOutputs: map[string]string{
			testPlanStepUUID: "No changes. Your infrastructure matches the configuration.",
		},
	})

	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     ghServer.URL,
		apiURLEnv:           tkServer.URL + "/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		planTemplateIDEnv:   testPlanTemplateID,
	}

	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
		HTTPClient:  tkServer.Client(),
		WaitPlan: func(context.Context) error {
			return errors.New("should not wait for already terminal job")
		},
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err != nil {
		t.Fatalf("plan reuse existing job: %v", err)
	}

	if len(ghMock.commentBodies) != 1 {
		t.Fatalf("expected only the completed result, got %v", ghMock.commentBodies)
	}

	if len(tkMock.submitted) != 0 || len(tkMock.discarded) != 0 {
		t.Fatalf(
			"expected reuse without submit/discard, got sub=%d disc=%d",
			len(tkMock.submitted),
			len(tkMock.discarded),
		)
	}

	if !strings.Contains(
		ghMock.comments[0].Body,
		`<td valign="top">✅ No changes</td><td valign="top"><code>#405</code></td>`,
	) || strings.Contains(ghMock.comments[0].Body, "<details>") {
		t.Fatalf("unexpected comment body:\n%s", ghMock.comments[0].Body)
	}
}

func TestPlanDoesNotReuseFailedJobForHeadCommit(t *testing.T) {
	fixture := createSubmitFixture(t)
	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestAlphaRootHCL: `locals { tag = "retry-failed-test" }`},
		"PR edits alpha",
	)

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	tkMock.addJob(&mockTerrakubeJob{
		id:          "406",
		workspaceID: submitTestAlphaWSID,
		comments:    "pr-42",
		templateID:  testPlanTemplateID,
		commitID:    prHead,
		statuses:    []reconcile.Status{reconcile.StatusFailed},
	})
	tkMock.onSubmit = func(job *mockTerrakubeJob) {
		job.statuses = []reconcile.Status{reconcile.StatusPending, reconcile.StatusNoChanges}
		job.steps = []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: "completed"}}
		job.stepOutputs = map[string]string{
			testPlanStepUUID: "No changes. Your infrastructure matches the configuration.",
		}
	}

	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     ghServer.URL,
		apiURLEnv:           tkServer.URL + "/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		planTemplateIDEnv:   testPlanTemplateID,
	}

	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
		HTTPClient:  tkServer.Client(),
		WaitPlan:    func(context.Context) error { return nil },
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err != nil {
		t.Fatalf("plan after failed job: %v", err)
	}

	if len(tkMock.discarded) != 0 {
		t.Fatalf("discarded = %v, want empty", tkMock.discarded)
	}

	if len(tkMock.submitted) != 1 {
		t.Fatalf("submitted count = %d, want 1", len(tkMock.submitted))
	}

	sub := tkMock.submitted[0]
	if sub.workspaceID != submitTestAlphaWSID || sub.overrideBranch != testPRFeatureBranch ||
		sub.commitID != prHead || sub.comments != "pr-42" || sub.templateID != testPlanTemplateID ||
		sub.id == "406" {
		t.Fatalf("unexpected submitted plan job: %+v", sub)
	}

	finalBody := ghMock.comments[0].Body
	if !strings.Contains(
		finalBody,
		`<td valign="top">✅ No changes</td><td valign="top"><code>#`+sub.id+"</code></td>",
	) || strings.Contains(finalBody, "#406") {
		t.Fatalf("unexpected comment body:\n%s", finalBody)
	}
}

func TestPlanPublishesEveryFailureLineBeforeReturningError(t *testing.T) {
	fixture := createSubmitFixture(t)
	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestAlphaRootHCL: `locals { broken = true }`},
		"Broken alpha edit",
	)

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	tkMock.onSubmit = func(job *mockTerrakubeJob) {
		job.statuses = []reconcile.Status{reconcile.StatusPending, reconcile.StatusFailed}
		job.stepOutputs = map[string]string{
			testPlanStepUUID: "Initializing...\nError: invalid attribute\n" +
				strings.Repeat("very verbose diagnostic line\n", 4000),
		}
	}

	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	env := map[string]string{
		"TERRAKUBE_PLAN_RUN_URL": "https://example.org/runs/42",
		githubRepositoryEnv:      submitTestRepoName,
		githubAuthEnv:            testGitHubToken,
		githubAPIURLEnv:          ghServer.URL,
		apiURLEnv:                tkServer.URL + "/api/v1",
		organizationIDEnv:        submitTestOrgID,
		templateIDEnv:            submitTestTemplateID,
		planTemplateIDEnv:        testPlanTemplateID,
	}

	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
		HTTPClient:  tkServer.Client(),
		WaitPlan:    func(context.Context) error { return nil },
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if !errors.Is(err, errTerrakubeRunFailed) {
		t.Fatalf("failed plan returned %v, want %v", err, errTerrakubeRunFailed)
	}

	var report strings.Builder

	for _, comment := range ghMock.comments {
		if len(comment.Body) >= testMaxCommentCeiling {
			t.Fatalf("comment size %d exceeds cap %d", len(comment.Body), testMaxCommentCeiling)
		}

		report.WriteString(comment.Body)
	}

	body := report.String()
	if !strings.Contains(body, "[❌ Plan failed](https://example.org/runs/42)") ||
		!strings.Contains(body, `</td><td valign="top">❌ Failed</td>`) ||
		!strings.Contains(body, "Error: invalid attribute") ||
		strings.Count(body, "very verbose diagnostic line") != 4000 {
		t.Fatalf("incomplete failed plan comment:\n%s", body[:min(len(body), 1000)])
	}
}

func TestPlanReportsCompletedWorkspaceWhileAnotherIsPending(t *testing.T) {
	backend := newMockTerrakubeHTTP(testPlanOIDCToken)
	backend.addJob(&mockTerrakubeJob{
		id:          "301",
		workspaceID: submitTestAlphaWSID,
		steps:       []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: stepStatusCompleted}},
		stepOutputs: map[string]string{
			testPlanStepUUID: "OpenTofu will perform the following actions:\n" +
				"  + resource \"null_resource\" \"ready\" {}\nPlan: 1 to add, 0 to change, 0 to destroy.",
		},
	})
	server := httptest.NewTLSServer(backend)
	defer server.Close()
	client := apiClient{
		BaseURL:      server.URL + "/api/v1",
		Organization: submitTestOrgID,
		Token:        func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
		Client:       server.Client(),
	}
	jobs := []trackedJob{
		{
			workspaceName: "alpha",
			workspaceID:   submitTestAlphaWSID,
			jobID:         "301",
			status:        reconcile.StatusCompleted,
		},
		{
			workspaceName: "beta",
			workspaceID:   submitTestBetaWSID,
			jobID:         "302",
			status:        reconcile.StatusPending,
		},
	}
	var body string
	polling := jobPolling{
		plans: jobs,
		progress: func() error {
			pages, renderErr := renderJobComment(
				planCommentMarker,
				planCommentHeading,
				runKindPlan,
				"abc1234",
				testDashboardURL,
				submitTestOrgID,
				jobs,
			)
			if renderErr != nil {
				t.Fatal(renderErr)
			}

			body = pages[0]

			return context.Canceled
		},
	}
	err := NewService(Dependencies{}).pollTrackedJobs(t.Context(), client, "", jobs, polling)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	for _, want := range []string{
		"<summary><code>alpha</code></summary>",
		"🟢 +1",
		`+   resource "null_resource" "ready"`,
		"<td><code>beta</code></td>",
		"⏳ Pending",
		submitTestBetaWSID + `/runs/302">View Terrakube run #302</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %s", want, body)
		}
	}
}

func TestFailedMainPlanSkipsApply(t *testing.T) {
	jobs := []trackedJob{{jobID: "301", workspaceName: "alpha", status: reconcile.StatusFailed}}
	polling := jobPolling{plans: slices.Clone(jobs), applies: slices.Clone(jobs)}
	stream := newJobStreamer(nil)
	stream.steps["301"] = []jobStep{
		{ID: testPlanStepUUID, Name: "Plan", Status: stepStatusFailed},
		{ID: testApplyStepUUID, Name: "Apply", Status: stepStatusNotExecuted},
	}
	stream.finished["301:"+testPlanStepUUID] = "Error: plan failed"
	if err := polling.refresh(t.Context(), apiClient{}, stream, jobs); err != nil {
		t.Fatal(err)
	}

	pages, renderErr := renderJobComment(
		applyCommentMarker,
		applyCommentHeading,
		runKindApply,
		"abc1234",
		"",
		"",
		polling.applies,
	)
	if renderErr != nil {
		t.Fatal(renderErr)
	}

	body := pages[0]
	if !strings.Contains(body, "⏭️ Skipped") || strings.Contains(body, "<details>") {
		t.Fatal(body)
	}
}

func TestSubmitReportsPlanAndApplySeparately(t *testing.T) {
	t.Run(
		"success and skipped apply after an empty plan",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			mergedCommit := commitOnBranch(
				t,
				fixture,
				"main",
				false,
				map[string]string{
					submitTestAlphaRootHCL: `locals { tag = "applied" }`,
					submitTestBetaRootHCL:  `locals { version = 42 }`,
				},
				"Merge PR #77",
			)
			if err := fixture.origin.PushContext(
				t.Context(),
				&git.PushOptions{RefSpecs: []config.RefSpec{submitTestMainRef}},
			); err != nil {
				t.Fatal(err)
			}

			tkMock := newMockTerrakubeHTTP(testDeployOIDCToken)
			tkMock.onSubmit = func(job *mockTerrakubeJob) {
				if job.workspaceID == submitTestAlphaWSID {
					job.statuses = []reconcile.Status{
						reconcile.StatusPending,
						reconcile.StatusCompleted,
					}
					job.steps = []jobStep{
						{ID: testPlanStepUUID, Name: "Plan", Status: "completed"},
						{ID: testApplyStepUUID, Name: "Apply", Status: "completed"},
					}
					job.stepOutputs = map[string]string{
						testPlanStepUUID: "Plan: 1 to add, 0 to change, 0 to destroy.",
						testApplyStepUUID: "Initializing...\n" +
							"\x1b[32mnull_resource.alpha: Creating...\x1b[0m\n" +
							"Apply complete! Resources: 1 added, 0 changed, 0 destroyed.\n",
					}

					return
				}

				job.statuses = []reconcile.Status{
					reconcile.StatusPending,
					reconcile.StatusNoChanges,
				}
				job.steps = []jobStep{
					{ID: testPlanStepUUID, Name: "Plan", Status: "completed"},
					{ID: testApplyStepUUID, Name: "Apply", Status: stepStatusNotExecuted},
				}
				job.stepOutputs = map[string]string{
					testPlanStepUUID: "Refreshing...\nNo changes. Infrastructure is up-to-date.\n",
				}
			}

			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			mergedAt := "2026-12-12T00:00:00Z"
			ghMock := newMockGitHubHTTP()
			preview := planCommentMarker + "\nOriginal preview\n" + mainPlanMarker
			ghMock.comments = []mockGitHubComment{
				{ID: 99, Body: preview},
			}
			ghMock.pullsBySHA[mergedCommit] = []mockGitHubPull{
				{
					Number:         76,
					State:          "closed",
					MergedAt:       &mergedAt,
					MergeCommitSHA: fixture.alphaEdit,
				},
				{Number: 77, State: "closed", MergedAt: &mergedAt, MergeCommitSHA: mergedCommit},
			}
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			env := map[string]string{
				githubRepositoryEnv: submitTestRepoName,
				githubAuthEnv:       testGitHubToken,
				githubAPIURLEnv:     ghServer.URL,
				apiURLEnv:           tkServer.URL + "/api/v1",
				organizationIDEnv:   submitTestOrgID,
				templateIDEnv:       submitTestTemplateID,
				dashboardURLEnv:     testDashboardURL,
				commentPREnv:        "true",
			}

			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token: func(_ context.Context, audience string) (string, error) {
					if audience != deploymentAudience {
						return "", fmt.Errorf("unexpected audience %s", audience)
					}

					return testDeployOIDCToken, nil
				},
				HTTPClient: tkServer.Client(),
				Wait:       func(context.Context) error { return nil },
			})

			if err := service.Submit(
				t.Context(),
				fixture.local,
				mergedCommit,
				mergedCommit,
			); err != nil {
				t.Fatalf("submit with comment-pr: %v", err)
			}

			if len(ghMock.comments) != 3 ||
				ghMock.comments[0].Body != preview {
				t.Fatalf("unexpected comments: %v", ghMock.comments)
			}

			main, apply := ghMock.comments[1].Body, ghMock.comments[2].Body
			for _, body := range []string{main, apply} {
				if strings.Count(body, submitTestAlphaWSID+"/runs/") != 2 ||
					strings.Count(body, submitTestBetaWSID+"/runs/") != 1 {
					t.Fatalf("expected links in both rows and only the alpha output: %s", body)
				}
			}

			if !strings.HasPrefix(main, mainPlanMarker) ||
				!strings.Contains(main, "🟢 +1") ||
				strings.Contains(main, "Apply complete!") {
				t.Fatal(main)
			}

			if !strings.HasPrefix(apply, applyCommentMarker) ||
				!strings.Contains(apply, "Apply complete!") ||
				!strings.Contains(apply, "✅ No changes") ||
				strings.Contains(apply, "<summary><code>beta") {
				t.Fatal(apply)
			}

			if err := service.Submit(
				t.Context(),
				fixture.local,
				mergedCommit,
				mergedCommit,
			); err != nil {
				t.Fatal(err)
			}

			if ghMock.postCount != 2 || len(ghMock.comments) != 3 {
				t.Fatal("retry duplicated comments")
			}
		},
	)

	t.Run(
		"no associated merged PR polls and writes summary without PR comments",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			tkMock := newMockTerrakubeHTTP(testDeployOIDCToken)
			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			ghMock := newMockGitHubHTTP()
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			summaryFile := filepath.Join(t.TempDir(), "step-summary.md")
			env := map[string]string{
				githubRepositoryEnv:  submitTestRepoName,
				githubAuthEnv:        testGitHubToken,
				githubAPIURLEnv:      ghServer.URL,
				apiURLEnv:            tkServer.URL + "/api/v1",
				organizationIDEnv:    submitTestOrgID,
				templateIDEnv:        submitTestTemplateID,
				githubStepSummaryEnv: summaryFile,
			}

			waitCalls := 0
			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testDeployOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				Wait: func(context.Context) error {
					waitCalls++

					return nil
				},
			})

			ctx := WithCommentPR(t.Context(), true)
			if err := service.Submit(
				ctx,
				fixture.local,
				fixture.betaEdit,
				fixture.betaEdit,
			); err != nil {
				t.Fatalf("submit without merged PR: %v", err)
			}

			if waitCalls == 0 {
				t.Fatalf("expected polling even when no merged PR found")
			}

			if ghMock.postCount != 0 || ghMock.patchCount != 0 {
				t.Fatalf("expected zero comment writes when no merged PR found")
			}

			summaryBytes, err := os.ReadFile(summaryFile)
			if err != nil {
				t.Fatalf("read step summary: %v", err)
			}

			summary := string(summaryBytes)
			if !strings.Contains(summary, applyCommentMarker) ||
				!strings.Contains(
					summary,
					mainPlanMarker,
				) || !strings.Contains(summary, "✅ No changes") {
				t.Fatalf("unexpected step summary without merged PR:\n%s", summary)
			}
		},
	)

	t.Run(
		"failed apply updates comment before returning error",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			tkMock := newMockTerrakubeHTTP(testDeployOIDCToken)
			tkMock.onSubmit = func(job *mockTerrakubeJob) {
				job.statuses = []reconcile.Status{reconcile.StatusPending, reconcile.StatusFailed}
				job.steps = []jobStep{
					{ID: testPlanStepUUID, Name: "Plan", Status: "completed"},
					{ID: testApplyStepUUID, Name: "Apply", Status: "failed"},
				}
				job.stepOutputs = map[string]string{
					testApplyStepUUID: "Error: provider rejected resource creation",
				}
			}

			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			mergedAt := "2026-12-12T00:00:00Z"
			ghMock := newMockGitHubHTTP()
			ghMock.pullsBySHA[fixture.betaEdit] = []mockGitHubPull{
				{
					Number:         88,
					State:          "closed",
					MergedAt:       &mergedAt,
					MergeCommitSHA: fixture.betaEdit,
				},
			}
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			env := map[string]string{
				githubRepositoryEnv: submitTestRepoName,
				githubAuthEnv:       testGitHubToken,
				githubAPIURLEnv:     ghServer.URL,
				apiURLEnv:           tkServer.URL + "/api/v1",
				organizationIDEnv:   submitTestOrgID,
				templateIDEnv:       submitTestTemplateID,
				commentPREnv:        "true",
			}

			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testDeployOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				Wait:        func(context.Context) error { return nil },
			})

			err := service.Submit(t.Context(), fixture.local, fixture.betaEdit, fixture.betaEdit)
			if !errors.Is(err, errTerrakubeRunFailed) {
				t.Fatalf("failed apply returned %v, want %v", err, errTerrakubeRunFailed)
			}

			if len(ghMock.comments) != 2 ||
				!strings.Contains(ghMock.comments[1].Body, "❌ Failed") ||
				!strings.Contains(
					ghMock.comments[1].Body,
					"Error: provider rejected resource creation",
				) {
				t.Fatalf("expected failed apply comment before error, got %+v", ghMock.comments)
			}
		},
	)
}

func TestRenderJobCommentFormattingAndCounts(t *testing.T) {
	t.Run(
		"plan shows diffs below the table and nonzero counts in each row",
		func(t *testing.T) {
			planOutput := "OpenTofu will perform the following actions:\n" +
				"  + resource \"null_resource\" \"app\" {}\nPlan: 72 to import, 1 to add, 2 to change, 3 to destroy.\n"
			jobs := []trackedJob{
				{
					workspaceName: "app-prod",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "41",
					status:        reconcile.StatusCompleted,
					counts:        extractPlanCounts(reconcile.StatusCompleted, planOutput),
					output:        planOutput,
				},
				{
					workspaceName: "shared-dns",
					workspaceID:   submitTestBetaWSID,
					jobID:         "42",
					status:        reconcile.StatusNoChanges,
					counts:        extractPlanCounts(reconcile.StatusNoChanges, "No changes."),
					output:        "No changes.",
				},
			}

			pages, renderErr := renderPlanResults(
				planCommentHeading,
				"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				planConfig{dashboardURL: testDashboardURL, organization: submitTestOrgID},
				jobs,
				true,
				nil,
			)
			if renderErr != nil {
				t.Fatal(renderErr)
			}

			rendered := pages[0]

			for _, want := range []string{
				"### 🔍 Terrakube Plan (PR) (`a1b2c3d`)",
				"This plan would destroy 3 resources!",
				"</table>\n\n<details><summary><code>app-prod</code></summary>\n\n<a href=\"",
				`/runs/41">View Terrakube run #41</a>` + "\n\n```diff\n",
				"📥 import:72&emsp;🟢 +1&emsp;🟡 ~2&emsp;🔴 <strong>-3</strong>",
				`/runs/41">View Terrakube run #41</a></td></tr>`,
				`<td valign="top">✅ No changes</td>`,
			} {
				if !strings.Contains(rendered, want) {
					t.Fatalf("rendered plan with imports missing %q:\n%s", want, rendered)
				}
			}
		},
	)

	t.Run(
		"formatPlanDiff moves plus and minus signs to column zero for diff highlighting",
		func(t *testing.T) {
			raw := strings.Join(
				[]string{
					"OpenTofu will perform the following actions:",
					"",
					"  # proxmox_acl.old will be destroyed",
					`  - resource "proxmox_acl" "old" {`,
					`      - path = "/" -> null`,
					"    }",
					"",
					"  # proxmox_acl.new will be created",
					`  + resource "proxmox_acl" "new" {`,
					`      + path = "/nodes/vp6670"`,
					"    }",
					"",
					`  -/+ resource "proxmox_acl" "replaced" {`,
					`      ~ role = "a" -> "b"`,
					"    }",
					"",
					"Plan: 1 to add, 1 to change, 1 to destroy.",
				},
				"\n",
			)

			got := formatPlanDiff(raw)

			want := strings.Join(
				[]string{
					"OpenTofu will perform the following actions:",
					"",
					"  # proxmox_acl.old will be destroyed",
					`-   resource "proxmox_acl" "old" {`,
					`-       path = "/" -> null`,
					"    }",
					"",
					"  # proxmox_acl.new will be created",
					`+   resource "proxmox_acl" "new" {`,
					`+       path = "/nodes/vp6670"`,
					"    }",
					"",
					`-  /+ resource "proxmox_acl" "replaced" {`,
					`-       role = "a"`,
					`+       role = "b"`,
					"    }",
					"",
					"Plan: 1 to add, 1 to change, 1 to destroy.",
				},
				"\n",
			)

			if got != want {
				t.Fatalf("formatPlanDiff mismatch:\ngot:\n%s\nwant:\n%s", got, want)
			}
		},
	)

	t.Run(
		"apply with imports and all status emojis without dashes",
		func(t *testing.T) {
			applyOutput := "Apply complete! Resources: 72 imported, 1 added, 1 changed, 0 destroyed.\n"
			jobs := []trackedJob{
				{
					workspaceName: "imported-ws",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "51",
					status:        reconcile.StatusCompleted,
					counts:        extractApplyCounts(reconcile.StatusCompleted, applyOutput),
					output:        applyOutput,
				},
				{
					workspaceName: "pending-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "52",
					status:        reconcile.StatusPending,
				},
				{
					workspaceName: "queued-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "53",
					status:        reconcile.StatusQueue,
				},
				{
					workspaceName: "running-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "54",
					status:        reconcile.StatusRunning,
				},
				{
					workspaceName: "waiting-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "55",
					status:        reconcile.StatusWaitingApproval,
				},
				{
					workspaceName: "approved-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "56",
					status:        reconcile.StatusApproved,
				},
				{
					workspaceName: "completed-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "57",
					status:        reconcile.StatusCompleted,
				},
				{
					workspaceName: "cancelled-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "58",
					status:        reconcile.StatusCancelled,
				},
				{
					workspaceName: "rejected-ws",
					workspaceID:   submitTestBetaWSID,
					jobID:         "59",
					status:        reconcile.StatusRejected,
				},
			}

			pages, renderErr := renderJobComment(
				applyCommentMarker,
				applyCommentHeading,
				runKindApply,
				"e4f5a6b7c8d9e4f5a6b7c8d9e4f5a6b7c8d9e4f5",
				"",
				submitTestOrgID,
				jobs,
			)
			if renderErr != nil {
				t.Fatal(renderErr)
			}

			rendered := pages[0]

			for _, want := range []string{
				"### 🚀 Terrakube Apply (Main) (`e4f5a6b`)",
				"📥 import:72&emsp;🟢 +1&emsp;🟡 ~1",
				"⏳ Pending",
				"⏳ Queued",
				"🔄 Running",
				"⏸️ Waiting for approval",
				"👍 Approved",
				"✅ Completed",
				"🚫 Cancelled",
				"🚫 Rejected",
				"<summary><code>imported-ws</code></summary>",
			} {
				if !strings.Contains(rendered, want) {
					t.Fatalf("rendered apply statuses missing %q:\n%s", want, rendered)
				}
			}

			for _, dash := range []string{"—", "–"} {
				if strings.Contains(rendered, dash) {
					t.Fatalf(
						"rendered comment unexpectedly contains typographic dash %q:\n%s",
						dash,
						rendered,
					)
				}
			}
		},
	)
}

func TestGitHubStickyCommentPagination(t *testing.T) {
	ghMock := newMockGitHubHTTP()
	ghMock.commentPages = map[string][]mockGitHubComment{
		"1": {{ID: 10, Body: "unrelated comment"}},
		"2": {{ID: 20, Body: planCommentMarker + "\nsecond page comment"}},
	}
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	env := map[string]string{
		githubAuthEnv:   testGitHubToken,
		githubAPIURLEnv: ghServer.URL,
	}

	client, err := newGitHubClient(
		func(key string) string { return env[key] },
		submitTestRepoName,
		ghServer.Client(),
	)
	if err != nil {
		t.Fatalf("newGitHubClient: %v", err)
	}

	commentID, found, err := client.findStickyComment(t.Context(), testPRNumber, planCommentMarker)
	if err != nil || !found || commentID != 20 {
		t.Fatalf("findStickyComment = (%d, %v, %v), want (20, true, nil)", commentID, found, err)
	}

	if ghMock.listCommentsReq != 2 {
		t.Fatalf("expected 2 paginated requests, got %d", ghMock.listCommentsReq)
	}
}

func TestPlanStreamsIncrementalLogsAndWritesStepSummary(t *testing.T) {
	fixture := createSubmitFixture(t)
	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestAlphaRootHCL: `locals { tag = "stream-test" }`},
		"PR edits alpha for streaming",
	)

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	tkMock.onSubmit = func(job *mockTerrakubeJob) {
		job.statuses = []reconcile.Status{
			reconcile.StatusPending,
			reconcile.StatusRunning,
			reconcile.StatusRunning,
			reconcile.StatusCompleted,
		}
		job.steps = []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: stepStatusNotExecuted}}
		job.stepOutputs = map[string]string{}
		job.onPoll = func(current *mockTerrakubeJob) {
			switch current.pollIndex {
			case 1:
				current.steps = []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: "running"}}
				current.stepOutputs[testPlanStepUUID] = "\x1b[32mInitializing the backend...\x1b[0m\n" +
					"Refreshing state...\n" +
					"\x1b[1mOpenTofu will"
			case 2:
				current.steps = []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: "running"}}
				current.stepOutputs[testPlanStepUUID] = "\x1b[32mInitializing the backend...\x1b[0m\n" +
					"Refreshing state...\n" +
					"\x1b[1mOpenTofu will perform the following actions:\x1b[0m\n" +
					"  + resource \"null_resource\" \"alpha\" {}\n"
			default:
				current.steps = []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: "completed"}}
				current.stepOutputs[testPlanStepUUID] = "\x1b[32mInitializing the backend...\x1b[0m\n" +
					"Refreshing state...\n" +
					"\x1b[1mOpenTofu will perform the following actions:\x1b[0m\n" +
					"  + resource \"null_resource\" \"alpha\" {}\n" +
					"\x1b[32mPlan: 1 to add, 0 to change, 0 to destroy.\x1b[0m"
			}
		}
	}

	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	owner := prepareTestComment(ghMock, prHead)
	summaryFile := filepath.Join(t.TempDir(), "step-summary.md")
	env := map[string]string{
		githubRepositoryEnv:  submitTestRepoName,
		githubAuthEnv:        testGitHubToken,
		githubAPIURLEnv:      ghServer.URL,
		apiURLEnv:            tkServer.URL + "/api/v1",
		organizationIDEnv:    submitTestOrgID,
		templateIDEnv:        submitTestTemplateID,
		planTemplateIDEnv:    testPlanTemplateID,
		dashboardURLEnv:      testDashboardURL,
		githubStepSummaryEnv: summaryFile,
		planCommentIDEnv:     "101",
		planCommentNewEnv:    "true",
		planOwnerEnv:         owner,
	}

	var out bytes.Buffer
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
		HTTPClient:  tkServer.Client(),
		WaitPlan:    func(context.Context) error { return nil },
		Output:      &out,
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err != nil {
		t.Fatalf("plan with log streaming: %v", err)
	}

	if ghMock.postCount != 0 || len(ghMock.commentBodies) != 3 {
		t.Fatalf("expected queued, running and final edits, got %v", ghMock.commentBodies)
	}

	queued, running, final := ghMock.commentBodies[0], ghMock.commentBodies[1], ghMock.commentBodies[2]
	if !strings.Contains(queued, "⏳ Pending") ||
		strings.Contains(queued, "Plan queued") ||
		strings.Contains(queued, "Planning in progress") ||
		strings.Contains(running, "Planning in progress") ||
		!strings.Contains(running, "🔄 Running") ||
		!strings.Contains(running, owner) ||
		strings.Contains(final, owner) ||
		strings.Contains(final, "Planning in progress") {
		t.Fatalf("unexpected plan comment sequence: %v", ghMock.commentBodies)
	}

	streamed := out.String()
	t.Logf("STREAMED_CONSOLE_OUTPUT_START\n%sSTREAMED_CONSOLE_OUTPUT_END", streamed)

	wantStream := "[alpha] Run #301 status: pending (" + testDashboardURL +
		"/organizations/" + submitTestOrgID + "/workspaces/" + submitTestAlphaWSID + "/runs/301)\n" +
		"[alpha] Run #301 status: running\n" +
		"==> [alpha] Run #301 - Plan\n" +
		"Initializing the backend...\n" +
		"Refreshing state...\n" +
		"OpenTofu will perform the following actions:\n" +
		"  + resource \"null_resource\" \"alpha\" {}\n" +
		"[alpha] Run #301 status: completed\n" +
		"Plan: 1 to add, 0 to change, 0 to destroy.\n"

	if streamed != wantStream {
		t.Fatalf("streamed console output mismatch:\ngot:\n%q\nwant:\n%q", streamed, wantStream)
	}

	if strings.Contains(streamed, "\x1b[") {
		t.Fatalf("streamed output unexpectedly contains ANSI escape sequences:\n%q", streamed)
	}

	summaryBytes, err := os.ReadFile(summaryFile)
	if err != nil {
		t.Fatalf("read step summary: %v", err)
	}

	summary := string(summaryBytes)
	t.Logf("STEP_SUMMARY_MARKDOWN_START\n%sSTEP_SUMMARY_MARKDOWN_END", summary)

	wantSummary := ghMock.comments[0].Body + "\n"
	if summary != wantSummary {
		t.Fatalf("step summary mismatch:\ngot:\n%s\nwant:\n%s", summary, wantSummary)
	}
}

func TestPlanStepSummaryEmptyAndFailure(t *testing.T) {
	t.Run(
		"empty plan without existing comment writes step summary",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			prHead := commitOnBranch(
				t,
				fixture,
				testPRFeatureBranch,
				true,
				map[string]string{submitTestUnrelatedFile: "docs only summary"},
				"Docs only summary PR",
			)

			tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			ghMock := newMockGitHubHTTP()
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			summaryFile := filepath.Join(t.TempDir(), "empty-summary.md")
			env := map[string]string{
				githubRepositoryEnv:  submitTestRepoName,
				githubAuthEnv:        testGitHubToken,
				githubAPIURLEnv:      ghServer.URL,
				apiURLEnv:            tkServer.URL + "/api/v1",
				organizationIDEnv:    submitTestOrgID,
				templateIDEnv:        submitTestTemplateID,
				planTemplateIDEnv:    testPlanTemplateID,
				githubStepSummaryEnv: summaryFile,
			}

			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				WaitPlan:    func(context.Context) error { return nil },
			})

			if err := service.Plan(
				t.Context(),
				PlanRequest{
					Checkout: fixture.local,
					Base:     fixture.alphaEdit,
					Head:     prHead,
					Branch:   testPRFeatureBranch,
					PRNumber: testPRNumber,
				},
			); err != nil {
				t.Fatalf("empty plan: %v", err)
			}

			summaryBytes, err := os.ReadFile(summaryFile)
			if err != nil {
				t.Fatalf("read empty plan summary: %v", err)
			}

			summary := string(summaryBytes)
			if !strings.Contains(summary, planCommentMarker) ||
				!strings.Contains(summary, "zero enrolled workspaces") {
				t.Fatalf("unexpected empty plan summary:\n%s", summary)
			}
		},
	)

	t.Run(
		"empty plan with existing comment writes step summary",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			prHead := commitOnBranch(
				t,
				fixture,
				testPRFeatureBranch,
				true,
				map[string]string{submitTestUnrelatedFile: "reverted for summary"},
				"Reverted PR",
			)

			tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			ghMock := newMockGitHubHTTP()
			ghMock.comments = []mockGitHubComment{
				{ID: 77, Body: planCommentMarker + "\nPrevious plan"},
			}
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			summaryFile := filepath.Join(t.TempDir(), "empty-existing-summary.md")
			env := map[string]string{
				githubRepositoryEnv:  submitTestRepoName,
				githubAuthEnv:        testGitHubToken,
				githubAPIURLEnv:      ghServer.URL,
				apiURLEnv:            tkServer.URL + "/api/v1",
				organizationIDEnv:    submitTestOrgID,
				templateIDEnv:        submitTestTemplateID,
				planTemplateIDEnv:    testPlanTemplateID,
				githubStepSummaryEnv: summaryFile,
			}

			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				WaitPlan:    func(context.Context) error { return nil },
			})

			if err := service.Plan(
				t.Context(),
				PlanRequest{
					Checkout: fixture.local,
					Base:     fixture.alphaEdit,
					Head:     prHead,
					Branch:   testPRFeatureBranch,
					PRNumber: testPRNumber,
				},
			); err != nil {
				t.Fatalf("empty plan with existing comment: %v", err)
			}

			summaryBytes, err := os.ReadFile(summaryFile)
			if err != nil {
				t.Fatalf("read empty plan summary: %v", err)
			}

			summary := string(summaryBytes)
			if !strings.Contains(summary, planCommentMarker) ||
				!strings.Contains(summary, "zero enrolled workspaces") {
				t.Fatalf("unexpected empty plan summary:\n%s", summary)
			}
		},
	)

	t.Run(
		"failing plan writes step summary before returning error",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			prHead := commitOnBranch(
				t,
				fixture,
				testPRFeatureBranch,
				true,
				map[string]string{submitTestAlphaRootHCL: `locals { invalid = true }`},
				"Failing alpha plan",
			)

			tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
			tkMock.onSubmit = func(job *mockTerrakubeJob) {
				job.statuses = []reconcile.Status{reconcile.StatusPending, reconcile.StatusFailed}
				job.stepOutputs = map[string]string{
					testPlanStepUUID: "Error: invalid configuration\n",
				}
			}
			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			ghMock := newMockGitHubHTTP()
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			summaryFile := filepath.Join(t.TempDir(), "failed-summary.md")
			env := map[string]string{
				githubRepositoryEnv:  submitTestRepoName,
				githubAuthEnv:        testGitHubToken,
				githubAPIURLEnv:      ghServer.URL,
				apiURLEnv:            tkServer.URL + "/api/v1",
				organizationIDEnv:    submitTestOrgID,
				templateIDEnv:        submitTestTemplateID,
				planTemplateIDEnv:    testPlanTemplateID,
				githubStepSummaryEnv: summaryFile,
			}

			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				WaitPlan:    func(context.Context) error { return nil },
			})

			err := service.Plan(
				t.Context(),
				PlanRequest{
					Checkout: fixture.local,
					Base:     fixture.alphaEdit,
					Head:     prHead,
					Branch:   testPRFeatureBranch,
					PRNumber: testPRNumber,
				},
			)
			if !errors.Is(err, errTerrakubeRunFailed) {
				t.Fatalf("failed plan returned %v, want %v", err, errTerrakubeRunFailed)
			}

			summaryBytes, readErr := os.ReadFile(summaryFile)
			if readErr != nil {
				t.Fatalf("read failed plan summary: %v", readErr)
			}

			summary := string(summaryBytes)
			if !strings.Contains(summary, `<td valign="top">❌ Failed</td>`) ||
				!strings.Contains(summary, "Error: invalid configuration") {
				t.Fatalf("unexpected failed plan summary:\n%s", summary)
			}
		},
	)
}

func TestRenderJobCommentTruncation(t *testing.T) {
	t.Run(
		"failed apply preserves start and trailing error block over 60 KB",
		func(t *testing.T) {
			headLine := "Modifying...\nfirst-resource-line\n"
			middleBlock := strings.Repeat(
				"│ module.network.resource: Still modifying... [10s elapsed]\n",
				1200,
			)
			errorBlock := "╷\n│ Error: failed to update virtual machine\n│   with proxmox_virtual_environment_vm.app\n╵\n"
			largeFailedOutput := headLine + middleBlock + errorBlock

			if len(largeFailedOutput) <= 60000 {
				t.Fatalf("test fixture must exceed 60 KB, got %d bytes", len(largeFailedOutput))
			}

			jobs := []trackedJob{
				{
					workspaceName: "app-prod",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "91",
					status:        reconcile.StatusFailed,
					output:        largeFailedOutput,
				},
			}

			pages, renderErr := renderJobComment(
				applyCommentMarker,
				applyCommentHeading,
				runKindApply,
				"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				testDashboardURL,
				submitTestOrgID,
				jobs,
			)
			if renderErr != nil {
				t.Fatal(renderErr)
			}

			for _, page := range pages {
				if len(page) > maxCommentBytes || !utf8.ValidString(page) {
					t.Fatalf("invalid failed apply comment of %d bytes", len(page))
				}
			}

			rendered := strings.Join(pages, "")
			if strings.Count(rendered, "Still modifying...") != 1200 {
				t.Fatal("failed apply lost log lines across pages")
			}

			for _, want := range []string{
				`/runs/91">View Terrakube run #91</a>` + "\n\n```text\n",
				"first-resource-line",
				"Still modifying...",
				"Error: failed to update virtual machine",
				"with proxmox_virtual_environment_vm.app",
			} {
				if !strings.Contains(rendered, want) {
					t.Fatalf("rendered failed apply comment missing %q", want)
				}
			}
		},
	)

	t.Run(
		"completed apply keeps prefix truncation over 60 KB",
		func(t *testing.T) {
			largeCompletedOutput := "Creating...\n" +
				strings.Repeat("module.network.resource: Creating...\n", 2000) +
				"Apply complete! Resources: 10 added, 0 changed, 0 destroyed.\n"

			jobs := []trackedJob{
				{
					workspaceName: "app-prod",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "92",
					status:        reconcile.StatusCompleted,
					counts: extractApplyCounts(
						reconcile.StatusCompleted,
						largeCompletedOutput,
					),
					output: largeCompletedOutput,
				},
			}

			pages, renderErr := renderJobComment(
				applyCommentMarker,
				applyCommentHeading,
				runKindApply,
				"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				testDashboardURL,
				submitTestOrgID,
				jobs,
			)
			if renderErr != nil {
				t.Fatal(renderErr)
			}

			rendered := pages[0]

			if len(rendered) > maxCommentBytes {
				t.Fatalf("rendered length = %d, want <= %d", len(rendered), maxCommentBytes)
			}

			if !strings.Contains(rendered, strings.TrimSpace(truncationNotice)) {
				t.Fatalf("rendered completed apply comment missing prefix truncation notice")
			}
		},
	)
}

func TestPlanSkipsRetiredWorkspaceRemovedFromHeadEnrollments(t *testing.T) {
	fixture := createSubmitFixture(t)
	retiredEnrollments := fmt.Sprintf(
		`{"version":1,"apps":[{"name":"configs","repository":%q,"deployments":[{"name":"alpha","root":"opentofu/alpha","workspace_id":%q,"enabled":true,"shared_inputs":[],"depends_on":[]},{"name":"disabled","root":"opentofu/disabled","workspace_id":%q,"enabled":false,"shared_inputs":[],"depends_on":[]}]}]}`,
		submitTestRepoName,
		submitTestAlphaWSID,
		submitTestDisabledWSID,
	)
	prHead := commitBranchChanges(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{
			registryPath:           retiredEnrollments,
			submitTestAlphaRootHCL: `locals { tag = "still-active" }`,
		},
		[]string{"opentofu/beta"},
		"Retire beta and update alpha",
	)

	tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
	tkMock.addJob(&mockTerrakubeJob{
		id:          "501",
		workspaceID: submitTestBetaWSID,
		comments:    "pr-42",
		templateID:  testPlanTemplateID,
		commitID:    fixture.alphaEdit,
		statuses:    []reconcile.Status{reconcile.StatusRunning},
	})
	tkServer := httptest.NewTLSServer(tkMock)
	defer tkServer.Close()

	ghMock := newMockGitHubHTTP()
	ghServer := httptest.NewServer(ghMock)
	defer ghServer.Close()

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
		githubAPIURLEnv:     ghServer.URL,
		apiURLEnv:           tkServer.URL + "/api/v1",
		organizationIDEnv:   submitTestOrgID,
		templateIDEnv:       submitTestTemplateID,
		planTemplateIDEnv:   testPlanTemplateID,
	}

	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
		HTTPClient:  tkServer.Client(),
		WaitPlan:    func(context.Context) error { return nil },
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout: fixture.local,
			Base:     fixture.alphaEdit,
			Head:     prHead,
			Branch:   testPRFeatureBranch,
			PRNumber: testPRNumber,
		},
	)
	if err != nil {
		t.Fatalf("plan PR retiring beta: %v", err)
	}

	if !slices.Equal(tkMock.discarded, []string{"501"}) {
		t.Fatalf("discarded = %v, want [501]", tkMock.discarded)
	}

	if len(tkMock.submitted) != 1 {
		t.Fatalf("submitted count = %d, want 1", len(tkMock.submitted))
	}

	if tkMock.submitted[0].workspaceID != submitTestAlphaWSID {
		t.Fatalf(
			"submitted workspace = %s, want %s",
			tkMock.submitted[0].workspaceID,
			submitTestAlphaWSID,
		)
	}

	if len(ghMock.comments) != 1 ||
		!strings.Contains(ghMock.comments[0].Body, "<code>alpha</code>") ||
		strings.Contains(ghMock.comments[0].Body, "<code>beta</code>") {
		t.Fatalf("unexpected comment body:\n%s", ghMock.comments[0].Body)
	}
}

func TestPlanRejectsInvalidHeadEnrollmentsAndDeletedEnrolledRoot(t *testing.T) {
	t.Run(
		"invalid head enrollments json returns error",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			prHead := commitOnBranch(
				t,
				fixture,
				testPRFeatureBranch,
				true,
				map[string]string{registryPath: `{"version":999,"apps":[]}`},
				"Break head enrollments",
			)

			tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			ghMock := newMockGitHubHTTP()
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			env := map[string]string{
				githubRepositoryEnv: submitTestRepoName,
				githubAuthEnv:       testGitHubToken,
				githubAPIURLEnv:     ghServer.URL,
				apiURLEnv:           tkServer.URL + "/api/v1",
				organizationIDEnv:   submitTestOrgID,
				templateIDEnv:       submitTestTemplateID,
				planTemplateIDEnv:   testPlanTemplateID,
			}

			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				WaitPlan:    func(context.Context) error { return nil },
			})

			err := service.Plan(
				t.Context(),
				PlanRequest{
					Checkout: fixture.local,
					Base:     fixture.alphaEdit,
					Head:     prHead,
					Branch:   testPRFeatureBranch,
					PRNumber: testPRNumber,
				},
			)
			if !errors.Is(err, errRegistry) {
				t.Fatalf("invalid head enrollments returned %v, want %v", err, errRegistry)
			}

			if tkMock.requestCount != 0 || ghMock.postCount != 0 || ghMock.patchCount != 0 {
				t.Fatalf(
					"expected zero external calls, got tk=%d post=%d patch=%d",
					tkMock.requestCount,
					ghMock.postCount,
					ghMock.patchCount,
				)
			}
		},
	)

	t.Run(
		"deleted root still enrolled at head returns error",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			prHead := commitBranchChanges(
				t,
				fixture,
				testPRFeatureBranch,
				true,
				nil,
				[]string{"opentofu/beta"},
				"Delete beta without updating enrollments",
			)

			tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			ghMock := newMockGitHubHTTP()
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			env := map[string]string{
				githubRepositoryEnv: submitTestRepoName,
				githubAuthEnv:       testGitHubToken,
				githubAPIURLEnv:     ghServer.URL,
				apiURLEnv:           tkServer.URL + "/api/v1",
				organizationIDEnv:   submitTestOrgID,
				templateIDEnv:       submitTestTemplateID,
				planTemplateIDEnv:   testPlanTemplateID,
			}

			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				WaitPlan:    func(context.Context) error { return nil },
			})

			err := service.Plan(
				t.Context(),
				PlanRequest{
					Checkout: fixture.local,
					Base:     fixture.alphaEdit,
					Head:     prHead,
					Branch:   testPRFeatureBranch,
					PRNumber: testPRNumber,
				},
			)
			if err == nil || !strings.Contains(err.Error(), "read enrolled root opentofu/beta") {
				t.Fatalf("deleted enrolled root returned %v, want missing enrolled root error", err)
			}

			if tkMock.requestCount != 0 || ghMock.postCount != 0 || ghMock.patchCount != 0 {
				t.Fatalf(
					"expected zero external calls, got tk=%d post=%d patch=%d",
					tkMock.requestCount,
					ghMock.postCount,
					ghMock.patchCount,
				)
			}
		},
	)
}

func TestPlanDestructiveGateRequiresAllowDestroyLabel(t *testing.T) {
	runCase := func(t *testing.T, labels []string) (error, []string) {
		t.Helper()
		fixture := createSubmitFixture(t)
		prHead := commitOnBranch(
			t,
			fixture,
			testPRFeatureBranch,
			true,
			map[string]string{submitTestAlphaRootHCL: `locals { tag = "destroy-gate" }`},
			"PR triggers destroy",
		)

		template := testPlanTemplateID
		if slices.Contains(labels, reviewedLabel) {
			template = submitTestDisabledWSID
		}

		tkMock := newMockTerrakubeHTTP(testPlanOIDCToken)
		tkMock.addJob(&mockTerrakubeJob{
			id:          "406",
			workspaceID: submitTestAlphaWSID,
			comments:    "pr-42",
			templateID:  template,
			commitID:    prHead,
			statuses:    []reconcile.Status{reconcile.StatusCompleted},
			steps:       []jobStep{{ID: testPlanStepUUID, Name: "Plan", Status: "completed"}},
			stepOutputs: map[string]string{
				testPlanStepUUID: "Plan: 1 to add, 0 to change, 2 to destroy.\n",
			},
		})

		tkServer := httptest.NewTLSServer(tkMock)
		defer tkServer.Close()

		ghMock := newMockGitHubHTTP()
		ghMock.labels = labels
		ghServer := httptest.NewServer(ghMock)
		defer ghServer.Close()

		env := map[string]string{
			reviewedPlanEnv:     submitTestDisabledWSID,
			githubRepositoryEnv: submitTestRepoName,
			githubActorEnv:      "example",
			githubAuthEnv:       testGitHubToken,
			githubAPIURLEnv:     ghServer.URL,
			apiURLEnv:           tkServer.URL + "/api/v1",
			organizationIDEnv:   submitTestOrgID,
			templateIDEnv:       submitTestTemplateID,
			planTemplateIDEnv:   testPlanTemplateID,
		}

		service := NewService(Dependencies{
			Environment: func(key string) string { return env[key] },
			Token:       func(context.Context, string) (string, error) { return testPlanOIDCToken, nil },
			HTTPClient:  tkServer.Client(),
			WaitPlan: func(context.Context) error {
				return errors.New("should not wait for already terminal job")
			},
		})

		err := service.Plan(
			t.Context(),
			PlanRequest{
				Checkout: fixture.local,
				Base:     fixture.alphaEdit,
				Head:     prHead,
				Branch:   testPRFeatureBranch,
				PRNumber: testPRNumber,
				Action:   labeledEventAction,
				Label:    reviewedLabel,
			},
		)

		return err, ghMock.commentBodies
	}

	t.Run(
		"maintenance approval preserves the destroy gate",
		func(t *testing.T) {
			err, comments := runCase(t, []string{reviewedLabel})
			if !errors.Is(err, errDestructivePlanBlocked) || len(comments) != 1 ||
				!strings.Contains(comments[0], "maintenance false positive") {
				t.Fatalf(
					"expected maintenance notice and blocked destroy, got %v %v",
					err,
					comments,
				)
			}
		},
	)

	t.Run(
		"blocks when label is absent",
		func(t *testing.T) {
			err, comments := runCase(t, nil)
			if !errors.Is(err, errDestructivePlanBlocked) {
				t.Fatalf("expected errDestructivePlanBlocked, got %v", err)
			}

			want := "> ⛔ **This plan would destroy 2 resources!**  \n" +
				"> The pull request requires the `allow-destroy` label."
			if len(comments) != 1 || !strings.Contains(comments[0], want) ||
				!strings.Contains(comments[0], "🟢 +1&emsp;🔴 <strong>-2</strong>") {
				t.Fatalf("expected comment with allow-destroy warning, got %v", comments)
			}
		},
	)

	t.Run(
		"allows when allow-destroy label is present",
		func(t *testing.T) {
			err, comments := runCase(t, []string{allowDestroyLabel})
			if err != nil {
				t.Fatalf("expected nil error with allow-destroy label, got %v", err)
			}

			if len(comments) != 1 || strings.Contains(comments[0], allowDestroyLabel) ||
				strings.Contains(comments[0], "⛔") ||
				!strings.Contains(comments[0], "🔴 <strong>-2</strong>") {
				t.Fatalf("expected clean plan comment, got %v", comments)
			}
		},
	)
}

func TestRenderPlanResultsMaintenanceBanner(t *testing.T) {
	sha := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	cfg := planConfig{dashboardURL: testDashboardURL, organization: submitTestOrgID}
	noticeOutput := "OpenTofu will perform the following actions:\n" +
		"  ~ resource \"helm_release\" \"terrakube\" {}\n" +
		"Plan: 0 to add, 1 to change, 0 to destroy.\n" +
		"Maintenance required: helm_release.terrakube in terrakube-service. The update operation can affect Terrakube and its database.\n" +
		"Run tofu-workflows maintenance begin from the operator machine.\n"

	t.Run(
		"shows banner above workspace table in report mode",
		func(t *testing.T) {
			jobs := []trackedJob{
				{
					workspaceName: "terrakube-service",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "51",
					status:        reconcile.StatusCompleted,
					counts:        extractPlanCounts(reconcile.StatusCompleted, noticeOutput),
					output:        noticeOutput,
				},
			}

			pages, err := renderPlanResults(planCommentHeading, sha, cfg, jobs, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			rendered := pages[0]
			bannerIdx := strings.Index(
				rendered,
				"This pull request requires operator maintenance before merging.",
			)
			tableIdx := strings.Index(rendered, "<table>")
			if bannerIdx < 0 || tableIdx < 0 || bannerIdx > tableIdx {
				t.Fatalf("expected maintenance banner before workspace table:\n%s", rendered)
			}

			if !strings.Contains(rendered, "Affected workspaces: `terrakube-service`.") {
				t.Fatalf("expected affected workspace in banner:\n%s", rendered)
			}
		},
	)

	t.Run(
		"shows banner above workspace table in enforce mode when plan fails",
		func(t *testing.T) {
			jobs := []trackedJob{
				{
					workspaceName: "terrakube-service",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "52",
					status:        reconcile.StatusFailed,
					output:        noticeOutput,
				},
			}

			pages, err := renderPlanResults(planCommentHeading, sha, cfg, jobs, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			rendered := pages[0]
			bannerIdx := strings.Index(
				rendered,
				"This pull request requires operator maintenance before merging.",
			)
			tableIdx := strings.Index(rendered, "<table>")
			if bannerIdx < 0 || tableIdx < 0 || bannerIdx > tableIdx {
				t.Fatalf(
					"expected maintenance banner before workspace table on failed plan:\n%s",
					rendered,
				)
			}
		},
	)

	t.Run(
		"shows manual label banner when label triggers maintenance",
		func(t *testing.T) {
			manualCfg := cfg
			manualCfg.manualMaintenanceLabel = "requires-maintenance"
			jobs := []trackedJob{
				{
					workspaceName: "app-prod",
					workspaceID:   submitTestAlphaWSID,
					jobID:         "53",
					status:        reconcile.StatusNoChanges,
					output:        "No changes.",
				},
			}

			pages, err := renderPlanResults(planCommentHeading, sha, manualCfg, jobs, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(
				pages[0],
				"This pull request has the `requires-maintenance` label.",
			) {
				t.Fatalf("expected manual maintenance label banner:\n%s", pages[0])
			}
		},
	)
}
