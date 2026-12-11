package terrakubequeue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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
		if jobID, ok := server.existing[filter]; ok {
			parts := strings.Split(filter, ";")
			wsID := strings.TrimPrefix(parts[0], "workspace.id==")
			comments := strings.TrimPrefix(parts[1], "comments==")
			body := fmt.Sprintf(
				`{"data":[{"type":"job","id":%q,"attributes":{"comments":%q,"templateReference":%q,"status":"completed"},"relationships":{"workspace":{"data":{"type":"workspace","id":%q}}}}]}`,
				jobID,
				comments,
				submitTestTemplateID,
				wsID,
			)

			return jsonResponse(http.StatusOK, body), nil
		}

		return jsonResponse(http.StatusOK, `{"data":[]}`), nil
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
		`{"version":1,"apps":[{"name":"configs","repository":%q,"deployments":[{"name":"alpha","root":"opentofu/alpha","workspace_id":%q,"enabled":true,"shared_inputs":[]},{"name":"beta","root":"opentofu/beta","workspace_id":%q,"enabled":true,"shared_inputs":[]},{"name":"disabled","root":"opentofu/disabled","workspace_id":%q,"enabled":false,"shared_inputs":[]}]}]}`,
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
		`{"version":1,"terrakube":{"api_url":%q,"organization_id":%q,"template_id":%q},"apps":[{"name":"configs","repository":%q,"deployments":[{"name":"alpha","root":"opentofu/alpha","workspace_id":%q,"enabled":true,"shared_inputs":[]},{"name":"beta","root":"opentofu/beta","workspace_id":%q,"enabled":true,"shared_inputs":[]}]}]}`,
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
