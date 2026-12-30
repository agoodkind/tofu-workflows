package terrakubequeue

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/google/go-github/v93/github"
)

const (
	appSHA         = "0123456789012345678901234567890123456789"
	appAPI         = "/repos/example/app/"
	qaPath         = "opentofu/alpha/release.json"
	productionPath = "opentofu/delta/release.json"
)

type releaseAPI struct {
	checks      []github.CheckRun
	deployments []github.Deployment
	statuses    map[int64][]github.DeploymentStatus
	denyChecks  bool
}

func (api *releaseAPI) request(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	if req.Header.Get("Authorization") != "Bearer reporting" {
		t.Fatal("application request used the wrong credential")
	}

	path := strings.TrimPrefix(req.URL.Path, appAPI)
	if api.denyChecks && strings.Contains(path, "check-runs") {
		return jsonResponse(http.StatusForbidden, `{"message":"cannot write checks"}`)
	}

	respond := func(value any) *http.Response {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}

		return jsonResponse(http.StatusOK, string(data))
	}
	decode := func(value any) {
		if err := json.NewDecoder(req.Body).Decode(value); err != nil {
			t.Fatal(err)
		}
	}

	var id int64
	switch {
	case path == "commits/"+appSHA+"/check-runs":
		return respond(map[string][]github.CheckRun{"check_runs": api.checks})
	case path == "check-runs":
		var run github.CheckRun
		decode(&run)
		run.ID = new(int64(len(api.checks) + 1))
		api.checks = append(api.checks, run)

		return respond(run)
	case strings.HasPrefix(path, "check-runs/"):
		if _, err := fmt.Sscanf(path, "check-runs/%d", &id); err != nil {
			t.Fatal(err)
		}

		decode(&api.checks[id-1])

		return respond(api.checks[id-1])
	case path == "deployments" && req.Method == http.MethodGet:
		return respond(api.deployments)
	case path == "deployments":
		var raw json.RawMessage
		decode(&raw)
		var request github.DeploymentRequest
		if err := json.Unmarshal(
			raw,
			&request,
		); err != nil || request.AutoMerge == nil || *request.AutoMerge || request.RequiredContexts == nil ||
			len(request.RequiredContexts) > 0 {
			t.Fatalf("invalid deployment request: %s", raw)
		}

		var deployment github.Deployment
		if err := json.Unmarshal(raw, &deployment); err != nil {
			t.Fatal(err)
		}

		deployment.ID = new(int64(len(api.deployments) + 1))
		api.deployments = append(api.deployments, deployment)

		return respond(deployment)
	case strings.HasPrefix(path, "deployments/"):
		if _, err := fmt.Sscanf(path, "deployments/%d/statuses", &id); err != nil {
			t.Fatal(err)
		}

		if req.Method == http.MethodGet {
			return respond(api.statuses[id])
		}

		var status github.DeploymentStatus
		decode(&status)
		api.statuses[id] = append([]github.DeploymentStatus{status}, api.statuses[id]...)

		return respond(status)
	default:
		t.Fatalf("unexpected application request %s %s", req.Method, path)

		return nil
	}
}

func setupRelease(
	t *testing.T,
	productionDependsOn ...string,
) (Service, *depFakeServer, *releaseAPI, string, string, string) {
	t.Helper()
	dir, _ := createFourWorkspaceDAGRepo(t)
	enabled := true
	catalog := registry{
		Version: 1,
		Apps: []application{
			{
				Name:       "app",
				Repository: "example/app",
				Deployments: []Target{
					{
						Name:            "app-qa",
						Environment:     "qa",
						Root:            "opentofu/alpha",
						WorkspaceID:     submitTestAlphaWSID,
						Enabled:         &enabled,
						Shared:          []string{},
						DependsOn:       []string{},
						ReleaseManifest: qaPath,
						ReleaseMode:     "direct",
					},
					{
						Name:            "app-prod",
						Environment:     "production",
						Root:            dagTestDeltaRoot,
						WorkspaceID:     dagTestDeltaWSID,
						Enabled:         &enabled,
						Shared:          []string{},
						DependsOn:       append([]string{}, productionDependsOn...),
						ReleaseManifest: productionPath,
						ReleaseMode:     "pull-request",
					},
				},
			},
		},
	}
	data, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}

	root := "locals { release = jsondecode(file(\"${path.module}/release.json\")) }\n"
	base := addRepoCommit(
		t,
		dir,
		map[string]string{
			registryPath:           string(data),
			submitTestAlphaRootHCL: root,
			dagTestDeltaRootTF:     root,
		},
		"enroll app",
	)
	manifest := fmt.Sprintf(`{"commit":%q}`, appSHA)
	head := addRepoCommit(
		t,
		dir,
		map[string]string{qaPath: manifest, productionPath: manifest},
		"release app",
	)

	fake := newDepFakeServer()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	service := newDepTestService(srv.URL, srv.Client(), func(context.Context) error { return nil })
	env := service.deps.Environment
	service.deps.Environment = func(key string) string {
		switch key {
		case releaseReportingEnv:
			return "true"
		case reportingAuthEnv:
			return "reporting"
		case dashboardURLEnv:
			return "https://dashboard.test"
		default:
			return env(key)
		}
	}
	api := &releaseAPI{statuses: map[int64][]github.DeploymentStatus{}}
	transport := service.deps.HTTPClient.Transport
	service.deps.HTTPClient.Transport = roundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.Path, appAPI) {
				return api.request(t, req), nil
			}

			return transport.RoundTrip(req)
		},
	)

	return service, fake, api, dir, base, head
}

func TestReleaseResults(t *testing.T) {
	service, fake, api, dir, base, head := setupRelease(t)
	fake.submitStatusByWS[dagTestDeltaWSID] = reconcile.StatusFailed
	if err := service.Submit(t.Context(), dir, base, head); !errors.Is(err, errTerrakubeRunFailed) {
		t.Fatalf("expected production failure, got %v", err)
	}

	if len(api.checks) != 2 || len(api.deployments) != 2 {
		t.Fatalf("expected a check and deployment per environment: %+v", api)
	}

	for index, want := range []string{"success", "failure"} {
		check := api.checks[index]
		deployment := api.deployments[index]
		history := api.statuses[deployment.GetID()]
		if check.GetHeadSHA() != appSHA || check.GetConclusion() != want ||
			check.GetName() != []string{
				"Deploy to QA",
				"Deploy to production",
			}[index] ||
			deployment.GetRef() != appSHA ||
			deployment.GetEnvironment() != []string{"qa", "production"}[index] ||
			history[0].GetState() != want ||
			history[len(history)-1].GetState() != "queued" ||
			check.GetDetailsURL() != history[0].GetLogURL() ||
			!strings.Contains(check.GetDetailsURL(), "/runs/") {
			t.Fatalf("unexpected result: %v %v %v", check, deployment, history)
		}
	}

	fake.submitStatusByWS[dagTestDeltaWSID] = reconcile.StatusCompleted
	if err := service.Submit(t.Context(), dir, base, head); err != nil {
		t.Fatal(err)
	}

	if len(api.checks) != 3 || len(api.deployments) != 3 ||
		api.checks[2].GetConclusion() != "success" ||
		api.deployments[2].GetEnvironment() != "production" {
		t.Fatalf("expected only a new production attempt: %+v", api)
	}
}

func TestReleaseSupersededAndUnchanged(t *testing.T) {
	service, fake, api, dir, base, head := setupRelease(t)
	newer := addRepoCommit(
		t,
		dir,
		map[string]string{submitTestAlphaRootHCL: "# infrastructure only\n"},
		"change infrastructure",
	)
	fake.addJob(submitTestAlphaWSID, newer, reconcile.StatusCompleted, "Apply complete!")
	if err := service.Submit(t.Context(), dir, base, newer); err != nil {
		t.Fatal(err)
	}

	if len(api.checks) != 2 || len(api.deployments) != 2 ||
		api.checks[0].GetConclusion() != "skipped" ||
		api.statuses[1][0].GetState() != "inactive" ||
		!slices.Equal(fake.submitOrder, []string{dagTestDeltaWSID + ":" + head}) {
		t.Fatalf("unexpected reports or applies: %+v %v", api, fake.submitOrder)
	}
}

func TestReportingErrorDoesNotRetryApplies(t *testing.T) {
	service, fake, api, dir, base, head := setupRelease(t)
	api.denyChecks = true
	err := service.Submit(t.Context(), dir, base, head)
	if err == nil || !strings.Contains(err.Error(), "list release checks") ||
		len(fake.submitOrder) != 2 ||
		len(api.deployments) != 2 ||
		api.statuses[1][0].GetState() != "success" ||
		api.statuses[2][0].GetState() != "success" {
		t.Fatalf("unexpected error or deploys: %v %v %+v", err, fake.submitOrder, api)
	}
}

func TestReleaseWaitingForFailedDependency(t *testing.T) {
	service, fake, api, dir, base, head := setupRelease(t, "app-qa")
	fake.submitStatusByWS[submitTestAlphaWSID] = reconcile.StatusRunning
	polls := 0
	service.deps.Wait = func(context.Context) error {
		polls++
		if polls > 2 {
			t.Fatal("queue did not finish after QA failed")
		}

		if polls == 2 {
			if api.checks[0].GetStatus() != "in_progress" {
				t.Fatalf("expected a running QA check: %+v", api)
			}

			if api.statuses[1][0].GetState() != "in_progress" {
				t.Fatalf("expected QA to run: %+v", api)
			}

			if api.checks[1].GetStatus() != "queued" || api.statuses[2][0].GetState() != "queued" {
				t.Fatalf("expected production to wait: %+v", api)
			}

			fake.setJobStatus(fake.jobs[0].id, reconcile.StatusFailed)
		}

		return nil
	}
	err := service.Submit(t.Context(), dir, base, head)
	if !errors.Is(err, errUpstreamBlocked) || len(fake.submitOrder) != 1 ||
		api.checks[1].GetConclusion() != "failure" || api.statuses[2][0].GetState() != "error" {
		t.Fatalf("expected a blocked production deployment: %v %+v", err, api)
	}
}

func TestReleaseMintsScopedGitHubAppToken(t *testing.T) {
	service, _, api, dir, base, head := setupRelease(t)
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})
	baseEnv := service.deps.Environment
	service.deps.Environment = func(key string) string {
		switch key {
		case reportingAuthEnv:
			return ""
		case reportingAppIDEnv:
			return "12345"
		case reportingAppPEMEnv:
			return string(pemBytes)
		default:
			return baseEnv(key)
		}
	}

	installLookups := 0
	tokenMints := 0
	baseTransport := service.deps.HTTPClient.Transport
	service.deps.HTTPClient.Transport = roundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && req.URL.Path == appAPI+"installation":
				installLookups++
				if !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
					t.Fatalf("expected JWT auth header, got %q", req.Header.Get("Authorization"))
				}

				return jsonResponse(http.StatusOK, `{"id":42}`), nil
			case req.Method == http.MethodPost &&
				req.URL.Path == "/app/installations/42/access_tokens":
				tokenMints++
				var opts github.InstallationTokenOptions
				if err := json.NewDecoder(req.Body).Decode(&opts); err != nil {
					t.Fatal(err)
				}

				if !slices.Equal(opts.Repositories, []string{"app"}) ||
					opts.Permissions == nil ||
					opts.Permissions.GetChecks() != "write" ||
					opts.Permissions.GetDeployments() != "write" {
					t.Fatalf("unexpected token scope: %+v", opts)
				}

				return jsonResponse(http.StatusCreated, `{"token":"reporting"}`), nil
			default:
				return baseTransport.RoundTrip(req)
			}
		},
	)

	if err := service.Submit(t.Context(), dir, base, head); err != nil {
		t.Fatalf("Submit() with App credentials = %v", err)
	}

	if installLookups != 1 || tokenMints != 1 {
		t.Fatalf(
			"expected one cached token exchange, got lookups=%d mints=%d",
			installLookups,
			tokenMints,
		)
	}

	if len(api.checks) != 2 || len(api.deployments) != 2 {
		t.Fatalf("expected reports for both environments: %+v", api)
	}
}
