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
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/file"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
)

const (
	submitTestOrgID         = "7efc00c8-a0b2-457b-bc78-61cf48a59871"
	submitTestTemplateID    = "c257b944-b2ab-4ab7-b089-29451055ae75"
	submitTestAlphaWSID     = "11111111-1111-4000-8000-111111111111"
	submitTestBetaWSID      = "22222222-2222-4000-8000-222222222222"
	submitTestDisabledWSID  = "33333333-3333-4000-8000-333333333333"
	submitTestRepoName      = "example/configuration"
	submitTestOIDCToken     = "oidc-test-token"
	submitTestAlphaRootHCL  = "opentofu/alpha/main.tf"
	submitTestBetaRootHCL   = "opentofu/beta/main.tf"
	submitTestDisabledHCL   = "opentofu/disabled/main.tf"
	submitTestSharedModHCL  = "opentofu/modules/common/main.tf"
	submitTestUnrelatedFile = "README.md"
	submitTestMainRef       = "refs/heads/main:refs/heads/main"
	submitTestSideBranch    = "side"
)

type submittedJob struct {
	workspaceID string
	commitID    string
	comments    string
	templateID  string
}

type fakeTerrakubeServer struct {
	restrictedWorkspaces map[string]bool
	submitted            []submittedJob
	existing             map[string]string
	existingStatus       map[string]reconcile.Status
	nextJobNumber        int
}

func (server *fakeTerrakubeServer) roundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get(authorizationHeader) != bearerPrefix+submitTestOIDCToken {
		return jsonResponse(http.StatusUnauthorized, `{"errors":[{"detail":"unauthorized"}]}`), nil
	}

	prefix := "/api/v1/organization/" + submitTestOrgID
	path := strings.TrimPrefix(req.URL.Path, prefix)

	if req.Method == http.MethodGet && strings.HasPrefix(path, workspaceAPIPath) {
		wsID := strings.TrimPrefix(path, workspaceAPIPath)
		restricted := server.restrictedWorkspaces[wsID]
		body := fmt.Sprintf(
			`{"data":{"type":"workspace","id":%q,"attributes":{"branch":"main","source":%q,"defaultTemplate":%q,"restrictApplyToConfiguredBranch":%t}}}`,
			wsID,
			expectedTestOrigin+".git",
			submitTestTemplateID,
			restricted,
		)

		return jsonResponse(http.StatusOK, body), nil
	}

	if req.Method == http.MethodGet && path == jobAPIPath {
		filter := req.URL.Query().Get(jobFilterParameter)
		var reqWS, reqComments, reqTemplate string

		for _, part := range strings.Split(filter, ";") {
			switch {
			case strings.HasPrefix(part, "workspace.id=="):
				reqWS = strings.TrimPrefix(part, "workspace.id==")
			case strings.HasPrefix(part, "comments=="):
				reqComments = strings.TrimPrefix(part, "comments==")
			case strings.HasPrefix(part, "templateReference=="):
				reqTemplate = strings.TrimPrefix(part, "templateReference==")
			}
		}

		var items []string

		for key, jobID := range server.existing {
			parts := strings.Split(key, ";")
			if len(parts) != 3 {
				continue
			}

			wsID := strings.TrimPrefix(parts[0], "workspace.id==")
			comments := strings.TrimPrefix(parts[1], "comments==")
			tplID := strings.TrimPrefix(parts[2], "templateReference==")
			if wsID != reqWS || (reqTemplate != "" && tplID != reqTemplate) ||
				(reqComments != "" && comments != reqComments) {
				continue
			}

			status := server.existingStatus[key]
			if status == "" {
				status = reconcile.StatusCompleted
			}

			commitID := strings.TrimPrefix(comments, jobCommentPrefix)
			if canonicalCommit(commitID) == "" {
				commitID = ""
			}

			items = append(
				items,
				fmt.Sprintf(
					`{"type":"job","id":%q,"attributes":{"comments":%q,"templateReference":%q,"status":%q,"commitId":%q},"relationships":{"workspace":{"data":{"type":"workspace","id":%q}}}}`,
					jobID,
					comments,
					tplID,
					status,
					commitID,
					wsID,
				),
			)
		}

		return jsonResponse(http.StatusOK, `{"data":[`+strings.Join(items, ",")+`]}`), nil
	}

	if req.Method == http.MethodPost && path == jobAPIPath {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}

		var payload envelope[resource]
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}

		server.nextJobNumber++
		jobID := fmt.Sprintf("%d", server.nextJobNumber)
		wsID := payload.Data.Relationships.Workspace.Data.ID
		rec := submittedJob{
			workspaceID: wsID,
			commitID:    payload.Data.Attributes.Commit,
			comments:    payload.Data.Attributes.Comments,
			templateID:  payload.Data.Attributes.Template,
		}
		server.submitted = append(server.submitted, rec)
		filter := fmt.Sprintf(jobFilterFormat, wsID, rec.comments, rec.templateID)
		server.existing[filter] = jobID
		if server.existingStatus != nil {
			server.existingStatus[filter] = reconcile.StatusCompleted
		}

		body := fmt.Sprintf(`{"data":{"type":"job","id":%q}}`, jobID)

		return jsonResponse(http.StatusCreated, body), nil
	}

	return jsonResponse(http.StatusNotFound, `{"errors":[{"detail":"not found"}]}`), nil
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type submitFixture struct {
	local      string
	worktree   *git.Worktree
	origin     *git.Remote
	repo       *git.Repository
	base       string
	unrelated  string
	sharedEdit string
	betaEdit   string
	alphaEdit  string
}

func createSubmitFixture(t *testing.T) submitFixture {
	t.Helper()

	remote := t.TempDir()
	local := t.TempDir()
	if _, err := git.PlainInit(remote, true); err != nil {
		t.Fatal(err)
	}

	localRepo, err := git.PlainInitWithOptions(
		local,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	wt, err := localRepo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	client.InstallProtocol("file", server.DefaultServer)
	t.Cleanup(func() { client.InstallProtocol("file", file.DefaultClient) })

	origin, err := localRepo.CreateRemote(&config.RemoteConfig{
		Name: "origin",
		URLs: []string{remote},
	})
	if err != nil {
		t.Fatal(err)
	}

	write := func(rel, content string) {
		full := filepath.Join(local, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) string {
		t.Helper()
		if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
			t.Fatal(err)
		}

		hash, err := wt.Commit(
			msg,
			&git.CommitOptions{
				Author: &object.Signature{
					Name:  "Submit Test",
					Email: "submit@example.invalid",
					When:  time.Unix(0, 0),
				},
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		return hash.String()
	}

	enrollments := fmt.Sprintf(
		`{"version":1,"apps":[{"name":"configs","repository":%q,"deployments":[{"name":"alpha","root":"opentofu/alpha","workspace_id":%q,"enabled":true,"shared_inputs":[],"depends_on":[]},{"name":"beta","root":"opentofu/beta","workspace_id":%q,"enabled":true,"shared_inputs":[],"depends_on":[]},{"name":"disabled","root":"opentofu/disabled","workspace_id":%q,"enabled":false,"shared_inputs":[],"depends_on":[]}]}]}`,
		submitTestRepoName,
		submitTestAlphaWSID,
		submitTestBetaWSID,
		submitTestDisabledWSID,
	)

	write(registryPath, enrollments)
	write(submitTestAlphaRootHCL, `module "common" { source = "../modules/common" }`)
	write(submitTestSharedModHCL, `locals { version = 1 }`)
	write(submitTestBetaRootHCL, `locals { version = 1 }`)
	write(submitTestDisabledHCL, `locals { version = 1 }`)
	base := commit("Initial workspaces")

	write(submitTestUnrelatedFile, "docs update")
	write(submitTestDisabledHCL, `locals { version = 2 }`)
	unrelated := commit("Unrelated and disabled edit")

	write(submitTestSharedModHCL, `locals { version = 2 }`)
	sharedEdit := commit("Update shared module")

	write(submitTestBetaRootHCL, `locals { version = 2 }`)
	betaEdit := commit("Update beta")

	write(
		submitTestAlphaRootHCL,
		`module "common" { source = "../modules/common" }`+"\n"+`locals { tag = "v2" }`,
	)
	alphaEdit := commit("Update alpha")

	if err := origin.PushContext(
		t.Context(),
		&git.PushOptions{RefSpecs: []config.RefSpec{submitTestMainRef}},
	); err != nil {
		t.Fatal(err)
	}

	return submitFixture{
		local:      local,
		worktree:   wt,
		origin:     origin,
		repo:       localRepo,
		base:       base,
		unrelated:  unrelated,
		sharedEdit: sharedEdit,
		betaEdit:   betaEdit,
		alphaEdit:  alphaEdit,
	}
}

func newTestSubmitService(server *fakeTerrakubeServer) Service {
	env := map[string]string{
		apiURLEnv:              receiptTestAPIURL,
		organizationIDEnv:      submitTestOrgID,
		templateIDEnv:          submitTestTemplateID,
		promotionRepositoryEnv: submitTestRepoName,
	}

	return NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token: func(_ context.Context, audience string) (string, error) {
			if audience != deploymentAudience {
				return "", fmt.Errorf("unexpected audience %s", audience)
			}

			return submitTestOIDCToken, nil
		},
		HTTPClient: &http.Client{Transport: receiptTransport(server.roundTrip)},
	})
}

func TestSubmitQueuesAffectedWorkspacesInMergeOrderAndDeduplicates(t *testing.T) {
	fixture := createSubmitFixture(t)
	fake := &fakeTerrakubeServer{existing: map[string]string{}}
	service := newTestSubmitService(fake)

	if err := service.Submit(
		t.Context(),
		fixture.local,
		fixture.base,
		fixture.alphaEdit,
	); err != nil {
		t.Fatalf("submit range: %v", err)
	}

	want := []submittedJob{
		{
			workspaceID: submitTestAlphaWSID,
			commitID:    fixture.sharedEdit,
			comments:    jobCommentPrefix + fixture.sharedEdit,
			templateID:  submitTestTemplateID,
		},
		{
			workspaceID: submitTestBetaWSID,
			commitID:    fixture.betaEdit,
			comments:    jobCommentPrefix + fixture.betaEdit,
			templateID:  submitTestTemplateID,
		},
		{
			workspaceID: submitTestAlphaWSID,
			commitID:    fixture.alphaEdit,
			comments:    jobCommentPrefix + fixture.alphaEdit,
			templateID:  submitTestTemplateID,
		},
	}
	if !reflect.DeepEqual(fake.submitted, want) {
		t.Fatalf("submitted jobs = %+v, want %+v", fake.submitted, want)
	}

	// Re-running over the same range skips already submitted jobs.
	if err := service.Submit(
		t.Context(),
		fixture.local,
		fixture.base,
		fixture.alphaEdit,
	); err != nil {
		t.Fatalf("repeat submit range: %v", err)
	}

	if len(fake.submitted) != len(want) {
		t.Fatalf(
			"repeat submit created duplicate jobs: got %d, want %d",
			len(fake.submitted),
			len(want),
		)
	}
}

func TestSubmitQueuesFreshJobWhenPriorJobFailed(t *testing.T) {
	fixture := createSubmitFixture(t)
	betaFilter := fmt.Sprintf(
		jobFilterFormat,
		submitTestBetaWSID,
		jobCommentPrefix+fixture.betaEdit,
		submitTestTemplateID,
	)
	alphaFilter := fmt.Sprintf(
		jobFilterFormat,
		submitTestAlphaWSID,
		jobCommentPrefix+fixture.alphaEdit,
		submitTestTemplateID,
	)
	fake := &fakeTerrakubeServer{
		existing: map[string]string{
			betaFilter:  "10",
			alphaFilter: "11",
		},
		existingStatus: map[string]reconcile.Status{
			betaFilter:  reconcile.StatusFailed,
			alphaFilter: reconcile.StatusCompleted,
		},
	}
	service := newTestSubmitService(fake)

	if err := service.Submit(
		t.Context(),
		fixture.local,
		fixture.sharedEdit,
		fixture.alphaEdit,
	); err != nil {
		t.Fatalf("submit with prior failed and completed jobs: %v", err)
	}

	want := []submittedJob{
		{
			workspaceID: submitTestBetaWSID,
			commitID:    fixture.betaEdit,
			comments:    jobCommentPrefix + fixture.betaEdit,
			templateID:  submitTestTemplateID,
		},
	}
	if !reflect.DeepEqual(fake.submitted, want) {
		t.Fatalf("submitted jobs = %+v, want %+v", fake.submitted, want)
	}

	selected, ok := selectReusableSubmitJob([]reconcile.Job{
		{ID: "9", Status: reconcile.StatusFailed},
		{ID: "12", Status: reconcile.StatusRunning},
		{ID: "15", Status: reconcile.StatusCompleted},
		{ID: "18", Status: reconcile.StatusCancelled},
		{ID: "19", Status: reconcile.StatusRejected},
	})
	if !ok || selected.ID != "15" {
		t.Fatalf("selectReusableSubmitJob = (%+v, %t), want job ID 15", selected, ok)
	}
}

func TestSubmitSingleCommitUsesFirstParent(t *testing.T) {
	fixture := createSubmitFixture(t)
	fake := &fakeTerrakubeServer{existing: map[string]string{}}
	service := newTestSubmitService(fake)

	if err := service.Submit(
		t.Context(),
		fixture.local,
		fixture.betaEdit,
		fixture.betaEdit,
	); err != nil {
		t.Fatalf("single commit submit: %v", err)
	}

	if len(fake.submitted) != 1 || fake.submitted[0].workspaceID != submitTestBetaWSID ||
		fake.submitted[0].commitID != fixture.betaEdit {
		t.Fatalf("single commit submitted %+v", fake.submitted)
	}
}

func TestSubmitRejectsBranchRestrictedWorkspace(t *testing.T) {
	fixture := createSubmitFixture(t)
	fake := &fakeTerrakubeServer{
		existing:             map[string]string{},
		restrictedWorkspaces: map[string]bool{submitTestBetaWSID: true},
	}
	service := newTestSubmitService(fake)

	err := service.Submit(t.Context(), fixture.local, fixture.betaEdit, fixture.betaEdit)
	if !errors.Is(err, errDirectWorkspacePolicy) {
		t.Fatalf("restricted workspace returned %v, want %v", err, errDirectWorkspacePolicy)
	}

	if len(fake.submitted) != 0 {
		t.Fatalf("restricted workspace submitted jobs: %+v", fake.submitted)
	}
}

func TestSubmitRejectsCommitOutsideMain(t *testing.T) {
	fixture := createSubmitFixture(t)
	if err := fixture.worktree.Checkout(&git.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(submitTestSideBranch),
		Create: true,
	}); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(fixture.local, submitTestBetaRootHCL),
		[]byte(`locals { version = 99 }`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	if err := fixture.worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}

	sideHash, err := fixture.worktree.Commit(
		"Side branch edit",
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Submit Test",
				Email: "submit@example.invalid",
				When:  time.Unix(0, 0),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	fake := &fakeTerrakubeServer{existing: map[string]string{}}
	service := newTestSubmitService(fake)

	err = service.Submit(t.Context(), fixture.local, fixture.alphaEdit, sideHash.String())
	if !errors.Is(err, errCommitOutsideMain) {
		t.Fatalf("side branch commit returned %v, want %v", err, errCommitOutsideMain)
	}
}

func TestSubmitFallsBackToEnrollmentTerrakubeConfigAndGitHubRepository(t *testing.T) {
	fixture := createSubmitFixture(t)
	enrollmentsWithTerrakube := fmt.Sprintf(
		`{"version":1,"terrakube":{"api_url":%q,"organization_id":%q,"template_id":%q},"apps":[{"name":"configs","repository":%q,"deployments":[{"name":"alpha","root":"opentofu/alpha","workspace_id":%q,"enabled":true,"shared_inputs":[],"depends_on":[]},{"name":"beta","root":"opentofu/beta","workspace_id":%q,"enabled":true,"shared_inputs":[],"depends_on":[]}]}]}`,
		receiptTestAPIURL,
		submitTestOrgID,
		submitTestTemplateID,
		submitTestRepoName,
		submitTestAlphaWSID,
		submitTestBetaWSID,
	)
	if err := os.WriteFile(
		filepath.Join(fixture.local, registryPath),
		[]byte(enrollmentsWithTerrakube),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	if err := fixture.worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}

	if _, err := fixture.worktree.Commit(
		"Add terrakube enrollment config",
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Submit Test",
				Email: "submit@example.invalid",
				When:  time.Unix(0, 0),
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	if err := fixture.origin.PushContext(
		t.Context(),
		&git.PushOptions{RefSpecs: []config.RefSpec{submitTestMainRef}},
	); err != nil {
		t.Fatal(err)
	}

	fake := &fakeTerrakubeServer{existing: map[string]string{}}
	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
	}
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
		Token: func(_ context.Context, audience string) (string, error) {
			if audience != deploymentAudience {
				return "", fmt.Errorf("unexpected audience %s", audience)
			}

			return submitTestOIDCToken, nil
		},
		HTTPClient: &http.Client{Transport: receiptTransport(fake.roundTrip)},
	})

	if err := service.Submit(
		t.Context(),
		fixture.local,
		fixture.betaEdit,
		fixture.betaEdit,
	); err != nil {
		t.Fatalf("submit using enrollment terrakube fallback: %v", err)
	}

	if len(fake.submitted) != 1 || fake.submitted[0].workspaceID != submitTestBetaWSID ||
		fake.submitted[0].commitID != fixture.betaEdit ||
		fake.submitted[0].templateID != submitTestTemplateID {
		t.Fatalf("submitted jobs = %+v", fake.submitted)
	}

	// Environment variables override the enrollment terrakube fallback and GITHUB_REPOSITORY.
	overrideFake := &fakeTerrakubeServer{existing: map[string]string{}}
	overrideEnv := map[string]string{
		promotionRepositoryEnv: submitTestRepoName,
		githubRepositoryEnv:    "wrong/repository",
		apiURLEnv:              receiptTestAPIURL,
	}
	overrideService := NewService(Dependencies{
		Environment: func(key string) string { return overrideEnv[key] },
		Token: func(_ context.Context, audience string) (string, error) {
			if audience != deploymentAudience {
				return "", fmt.Errorf("unexpected audience %s", audience)
			}

			return submitTestOIDCToken, nil
		},
		HTTPClient: &http.Client{Transport: receiptTransport(overrideFake.roundTrip)},
	})

	if err := overrideService.Submit(
		t.Context(),
		fixture.local,
		fixture.betaEdit,
		fixture.betaEdit,
	); err != nil {
		t.Fatalf("submit with env override and enrollment fallback: %v", err)
	}

	if len(overrideFake.submitted) != 1 ||
		overrideFake.submitted[0].workspaceID != submitTestBetaWSID {
		t.Fatalf("override submitted jobs = %+v", overrideFake.submitted)
	}
}

func TestSubmitRejectsMissingTerrakubeConfigOrRepository(t *testing.T) {
	fixture := createSubmitFixture(t)
	fake := &fakeTerrakubeServer{existing: map[string]string{}}

	t.Run(
		"missing repository",
		func(t *testing.T) {
			env := map[string]string{
				apiURLEnv:         receiptTestAPIURL,
				organizationIDEnv: submitTestOrgID,
				templateIDEnv:     submitTestTemplateID,
			}
			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return submitTestOIDCToken, nil },
				HTTPClient:  &http.Client{Transport: receiptTransport(fake.roundTrip)},
			})

			err := service.Submit(t.Context(), fixture.local, fixture.betaEdit, fixture.betaEdit)
			if !errors.Is(err, errSubmitRepository) {
				t.Fatalf("missing repository returned %v, want %v", err, errSubmitRepository)
			}
		},
	)

	t.Run(
		"missing terrakube api settings from both env and enrollment",
		func(t *testing.T) {
			env := map[string]string{
				githubRepositoryEnv: submitTestRepoName,
			}
			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return submitTestOIDCToken, nil },
				HTTPClient:  &http.Client{Transport: receiptTransport(fake.roundTrip)},
			})

			err := service.Submit(t.Context(), fixture.local, fixture.betaEdit, fixture.betaEdit)
			if !errors.Is(err, errAPIURL) {
				t.Fatalf("missing API settings returned %v, want %v", err, errAPIURL)
			}
		},
	)
}

func TestSubmitStreamsApplyLogsAndWritesStepSummary(t *testing.T) {
	t.Run(
		"with merged PR streams Plan and Apply steps and writes summary",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			tkMock := newMockTerrakubeHTTP(testDeployOIDCToken)
			tkMock.onSubmit = func(job *mockTerrakubeJob) {
				job.statuses = []reconcile.Status{
					reconcile.StatusPending,
					reconcile.StatusRunning,
					reconcile.StatusRunning,
					reconcile.StatusCompleted,
				}
				job.steps = []jobStep{
					{ID: testPlanStepUUID, Name: "Plan", Status: stepStatusNotExecuted},
					{ID: testApplyStepUUID, Name: "Apply", Status: stepStatusNotExecuted},
				}
				job.stepOutputs = map[string]string{}
				job.onPoll = func(current *mockTerrakubeJob) {
					switch current.pollIndex {
					case 1:
						current.steps = []jobStep{
							{ID: testPlanStepUUID, Name: "Plan", Status: "completed"},
							{ID: testApplyStepUUID, Name: "Apply", Status: "running"},
						}
						current.stepOutputs[testPlanStepUUID] = "Plan: 1 to add, 0 to change, 0 to destroy.\n"
						current.stepOutputs[testApplyStepUUID] = "\x1b[32mnull_resource.beta: Creating...\x1b[0m\n"
					case 2:
						current.steps = []jobStep{
							{ID: testPlanStepUUID, Name: "Plan", Status: "completed"},
							{ID: testApplyStepUUID, Name: "Apply", Status: "running"},
						}
						current.stepOutputs[testPlanStepUUID] = "Plan: 1 to add, 0 to change, 0 to destroy.\n"
						current.stepOutputs[testApplyStepUUID] = "\x1b[32mnull_resource.beta: Creating...\x1b[0m\n" +
							"\x1b[32mnull_resource.beta: Creation complete after 1s\x1b[0m\n"
					default:
						current.steps = []jobStep{
							{ID: testPlanStepUUID, Name: "Plan", Status: "completed"},
							{ID: testApplyStepUUID, Name: "Apply", Status: "completed"},
						}
						current.stepOutputs[testPlanStepUUID] = "Plan: 1 to add, 0 to change, 0 to destroy.\n"
						current.stepOutputs[testApplyStepUUID] = "\x1b[32mnull_resource.beta: Creating...\x1b[0m\n" +
							"\x1b[32mnull_resource.beta: Creation complete after 1s\x1b[0m\n" +
							"Apply complete! Resources: 1 added, 0 changed, 0 destroyed."
					}
				}
			}

			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			mergedAt := "2026-12-14T00:00:00Z"
			ghMock := newMockGitHubHTTP()
			ghMock.pullsBySHA[fixture.betaEdit] = []mockGitHubPull{
				{
					Number:         91,
					State:          "closed",
					MergedAt:       &mergedAt,
					MergeCommitSHA: fixture.betaEdit,
				},
			}
			ghServer := httptest.NewServer(ghMock)
			defer ghServer.Close()

			summaryFile := filepath.Join(t.TempDir(), "apply-pr-summary.md")
			env := map[string]string{
				githubRepositoryEnv:  submitTestRepoName,
				githubAuthEnv:        testGitHubToken,
				githubAPIURLEnv:      ghServer.URL,
				apiURLEnv:            tkServer.URL + "/api/v1",
				organizationIDEnv:    submitTestOrgID,
				templateIDEnv:        submitTestTemplateID,
				dashboardURLEnv:      testDashboardURL,
				commentPREnv:         "true",
				githubStepSummaryEnv: summaryFile,
			}

			var out bytes.Buffer
			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testDeployOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				Wait:        func(context.Context) error { return nil },
				Output:      &out,
			})

			if err := service.Submit(
				t.Context(),
				fixture.local,
				fixture.betaEdit,
				fixture.betaEdit,
			); err != nil {
				t.Fatalf("submit with merged PR streaming: %v", err)
			}

			runningApply := func(body string) bool {
				return strings.HasPrefix(body, applyCommentMarker) &&
					strings.Contains(body, "🔄 Running")
			}
			if !slices.ContainsFunc(ghMock.commentBodies, runningApply) {
				t.Fatal("missing apply progress")
			}

			streamed := out.String()
			wantStream := "[beta] Run #301 status: pending (" + testDashboardURL +
				"/organizations/" + submitTestOrgID + "/workspaces/" + submitTestBetaWSID + "/runs/301)\n" +
				"[beta] Run #301 status: running\n" +
				"==> [beta] Run #301 - Plan\n" +
				"Plan: 1 to add, 0 to change, 0 to destroy.\n" +
				"==> [beta] Run #301 - Apply\n" +
				"null_resource.beta: Creating...\n" +
				"null_resource.beta: Creation complete after 1s\n" +
				"[beta] Run #301 status: completed\n" +
				"Apply complete! Resources: 1 added, 0 changed, 0 destroyed.\n"

			if streamed != wantStream {
				t.Fatalf(
					"apply streamed output mismatch:\ngot:\n%q\nwant:\n%q",
					streamed,
					wantStream,
				)
			}

			summaryBytes, err := os.ReadFile(summaryFile)
			if err != nil {
				t.Fatalf("read apply summary: %v", err)
			}

			if string(summaryBytes) != ghMock.comments[0].Body+"\n"+ghMock.comments[1].Body+"\n" {
				t.Fatalf("apply step summary did not match PR comment")
			}
		},
	)

	t.Run(
		"without GitHub token streams logs and writes summary without PR comments",
		func(t *testing.T) {
			fixture := createSubmitFixture(t)
			tkMock := newMockTerrakubeHTTP(testDeployOIDCToken)
			tkMock.onSubmit = func(job *mockTerrakubeJob) {
				job.statuses = []reconcile.Status{
					reconcile.StatusPending,
					reconcile.StatusRunning,
					reconcile.StatusCompleted,
				}
				job.steps = []jobStep{
					{ID: testApplyStepUUID, Name: "Apply", Status: "running"},
				}
				job.stepOutputs = map[string]string{
					testApplyStepUUID: "Apply complete! Resources: 0 added, 1 changed, 0 destroyed.\n",
				}
			}

			tkServer := httptest.NewTLSServer(tkMock)
			defer tkServer.Close()

			summaryFile := filepath.Join(t.TempDir(), "direct-push-summary.md")
			env := map[string]string{
				githubRepositoryEnv:  submitTestRepoName,
				apiURLEnv:            tkServer.URL + "/api/v1",
				organizationIDEnv:    submitTestOrgID,
				templateIDEnv:        submitTestTemplateID,
				commentPREnv:         "true",
				githubStepSummaryEnv: summaryFile,
			}

			var out bytes.Buffer
			service := NewService(Dependencies{
				Environment: func(key string) string { return env[key] },
				Token:       func(context.Context, string) (string, error) { return testDeployOIDCToken, nil },
				HTTPClient:  tkServer.Client(),
				Wait:        func(context.Context) error { return nil },
				Output:      &out,
			})

			if err := service.Submit(
				t.Context(),
				fixture.local,
				fixture.betaEdit,
				fixture.betaEdit,
			); err != nil {
				t.Fatalf("submit without GitHub token: %v", err)
			}

			streamed := out.String()
			if !strings.Contains(streamed, "[beta] Run #301 status: pending\n") ||
				!strings.Contains(streamed, "==> [beta] Run #301 - Apply\n") ||
				!strings.Contains(
					streamed,
					"Apply complete! Resources: 0 added, 1 changed, 0 destroyed.\n",
				) {
				t.Fatalf("unexpected direct push streamed output:\n%s", streamed)
			}

			summaryBytes, err := os.ReadFile(summaryFile)
			if err != nil {
				t.Fatalf("read direct push summary: %v", err)
			}

			summary := string(summaryBytes)
			if !strings.Contains(summary, applyCommentMarker) ||
				!strings.Contains(summary, "🟡 ~1") {
				t.Fatalf("unexpected direct push summary:\n%s", summary)
			}
		},
	)
}
