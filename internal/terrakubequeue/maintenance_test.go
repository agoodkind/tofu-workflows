package terrakubequeue

import (
	"fmt"
	"net/http"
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
									`[{"number":42,"merged_at":"2026-01-02T00:00:00Z","merge_commit_sha":%q,"head":{"sha":%q},"base":{"ref":"main"},"labels":[{"name":"false-positive-enforce"}]}]`,
									merge,
									head,
								),
							), nil
						case strings.HasSuffix(req.URL.Path, "/events"):
							return jsonResponse(
								http.StatusOK,
								fmt.Sprintf(
									`[{"event":"labeled","actor":{"login":%q},"created_at":"2026-01-01T00:00:00Z","label":{"name":"false-positive-enforce"}}]`,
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
