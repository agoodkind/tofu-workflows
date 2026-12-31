package terrakubequeue

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReviewedMaintenanceApply(t *testing.T) {
	head := strings.Repeat("a", 40)

	merge := strings.Repeat("b", 40)
	for _, test := range []struct{ name, actor, commit, template string }{
		{"owner approved final revision", "example", head, submitTestBetaWSID},
		{"new push", "example", merge, submitTestTemplateID},
		{"other actor", "other", head, submitTestTemplateID},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				fake := &fakeTerrakubeServer{existing: map[string]string{}}
				service := newTestSubmitService(fake)
				service.deps.HTTPClient.Transport = receiptTransport(
					func(req *http.Request) (*http.Response, error) {
						switch {
						case strings.HasSuffix(req.URL.Path, "/pulls"):
							return jsonResponse(
								http.StatusOK,
								fmt.Sprintf(
									`[{"number":42,"merged_at":"2026-01-02T00:00:00Z","merge_commit_sha":%q,"head":{"sha":%q},"base":{"ref":"main"},"labels":[{"name":"maintenance-false-positive"}]}]`,
									merge,
									head,
								),
							), nil
						case strings.HasSuffix(req.URL.Path, "/events"):
							return jsonResponse(
								http.StatusOK,
								fmt.Sprintf(
									`[{"event":"labeled","actor":{"login":%q},"created_at":"2026-01-01T00:00:00Z","label":{"name":"maintenance-false-positive"}}]`,
									test.actor,
								),
							), nil
						case strings.Contains(
							req.URL.Query().Get(jobFilterParameter),
							"comments==pr-42",
						):
							return jsonResponse(
								http.StatusOK,
								fmt.Sprintf(
									`{"data":[{"type":"job","id":"7","attributes":{"comments":"pr-42","templateReference":%q,"commitId":%q,"status":"completed"},"relationships":{"workspace":{"data":{"id":%q}}}}]}`,
									submitTestDisabledWSID,
									test.commit,
									submitTestAlphaWSID,
								),
							), nil
						default:
							return fake.roundTrip(req)
						}
					},
				)
				client, err := newGitHubClientWithToken(
					service.deps.Environment,
					submitTestRepoName,
					submitTestOIDCToken,
					service.deps.HTTPClient,
				)
				if err != nil {
					t.Fatal(err)
				}

				cfg, err := service.readSubmitConfig(nil)
				if err != nil {
					t.Fatal(err)
				}

				cfg.reviewedPlan = submitTestDisabledWSID
				cfg.reviewedTemplate = submitTestBetaWSID
				cfg.approval, err = client.maintenanceApproval(t.Context(), merge)
				if err != nil {
					t.Fatal(err)
				}

				entry := Target{Name: "alpha", WorkspaceID: submitTestAlphaWSID}

				for range 2 {
					if _, err = service.submitWorkspaceCommit(
						t.Context(),
						cfg,
						entry,
						map[string]bool{},
						merge,
					); err != nil {
						t.Fatal(err)
					}
				}

				if len(fake.submitted) != 1 || fake.submitted[0].templateID != test.template {
					t.Fatalf("submitted %+v", fake.submitted)
				}
			},
		)
	}
}

func TestReviewedPlanApprovedChecksEventActorAttemptAndLabels(t *testing.T) {
	cases := []struct {
		name    string
		action  string
		label   string
		actor   string
		attempt string
		labels  []string
		want    bool
	}{
		{
			name:    "owner labeled maintenance-false-positive on first attempt",
			action:  labeledEventAction,
			label:   reviewedLabel,
			actor:   "example",
			attempt: "1",
			labels:  []string{reviewedLabel},
			want:    true,
		},
		{
			name:    "synchronize event requires fresh label approval",
			action:  "synchronize",
			label:   "",
			actor:   "example",
			attempt: "1",
			labels:  []string{reviewedLabel},
			want:    false,
		},
		{
			name:    "other actor cannot approve false positive",
			action:  labeledEventAction,
			label:   reviewedLabel,
			actor:   "other",
			attempt: "1",
			labels:  []string{reviewedLabel},
			want:    false,
		},
		{
			name:    "rerun attempt cannot reuse false positive approval",
			action:  labeledEventAction,
			label:   reviewedLabel,
			actor:   "example",
			attempt: "2",
			labels:  []string{reviewedLabel},
			want:    false,
		},
		{
			name:    "requires-maintenance label blocks false positive approval",
			action:  labeledEventAction,
			label:   reviewedLabel,
			actor:   "example",
			attempt: "1",
			labels:  []string{reviewedLabel, manualMaintenanceLabel},
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				ghMock := newMockGitHubHTTP()
				ghMock.labels = tc.labels
				ghServer := httptest.NewServer(ghMock)
				defer ghServer.Close()

				env := map[string]string{
					githubRepositoryEnv: submitTestRepoName,
					githubAuthEnv:       testGitHubToken,
					githubAPIURLEnv:     ghServer.URL,
					githubActorEnv:      tc.actor,
					githubRunAttemptEnv: tc.attempt,
				}
				service := NewService(Dependencies{
					Environment: func(key string) string { return env[key] },
					HTTPClient:  ghServer.Client(),
				})
				ghClient, err := newGitHubClient(
					service.deps.Environment,
					submitTestRepoName,
					ghServer.Client(),
				)
				if err != nil {
					t.Fatal(err)
				}

				got, err := service.reviewedPlanApproved(
					t.Context(),
					ghClient,
					PlanRequest{
						PRNumber: testPRNumber,
						Action:   tc.action,
						Label:    tc.label,
					},
				)
				if err != nil {
					t.Fatal(err)
				}

				if got != tc.want {
					t.Fatalf("reviewedPlanApproved() = %t, want %t", got, tc.want)
				}
			},
		)
	}
}

func TestPlanSkipsForkPullRequest(t *testing.T) {
	fixture := createSubmitFixture(t)
	prHead := commitOnBranch(
		t,
		fixture,
		testPRFeatureBranch,
		true,
		map[string]string{submitTestAlphaRootHCL: `locals { tag = "fork-pr" }`},
		"Fork PR edit",
	)

	env := map[string]string{
		githubRepositoryEnv: submitTestRepoName,
		githubAuthEnv:       testGitHubToken,
	}
	service := NewService(Dependencies{
		Environment: func(key string) string { return env[key] },
	})

	err := service.Plan(
		t.Context(),
		PlanRequest{
			Checkout:       fixture.local,
			Base:           fixture.alphaEdit,
			Head:           prHead,
			Branch:         testPRFeatureBranch,
			PRNumber:       testPRNumber,
			HeadRepository: "fork-owner/configuration",
		},
	)
	if err != nil {
		t.Fatalf("expected fork PR to skip cleanly, got %v", err)
	}
}
