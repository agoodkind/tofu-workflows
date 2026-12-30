package terrakubequeue

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCommitStatusIsPendingOnLaterPage(t *testing.T) {
	for _, test := range []struct {
		name        string
		body        string
		wantPending bool
		wantError   bool
	}{
		{
			name:        "pending apply",
			body:        `{"statuses":[{"context":"terrakube/apply","state":"pending"}]}`,
			wantPending: true,
		},
		{
			name: "unrelated pending workspace",
			body: `{"statuses":[{"context":"Terrakube - goodkind - beta","state":"pending"}]}`,
		},
		{name: "GitHub fails on the next page", wantError: true},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				transport := receiptTransport(func(req *http.Request) (*http.Response, error) {
					header := make(http.Header)
					code := http.StatusOK
					body := test.body

					switch req.URL.Query().Get("page") {
					case "", "1":
						header.Set("Link", `<https://api.github.com/status?page=2>; rel="next"`)
						body = `{"statuses":[{"context":"Terrakube - goodkind - alpha","state":"success"}]}`
					case "2":
						if test.wantError {
							code = http.StatusBadGateway
						}
					default:
						t.Fatalf("unexpected request for %s", req.URL)
					}

					return &http.Response{
						StatusCode: code,
						Header:     header,
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				})
				client, err := newGitHubClientWithToken(
					func(string) string { return "" },
					submitTestRepoName,
					testGitHubToken,
					&http.Client{Transport: transport},
				)
				if err != nil {
					t.Fatal(err)
				}

				pending, err := client.commitStatusIsPending(t.Context(), retryTestCommitSHA)
				if pending != test.wantPending || (err != nil) != test.wantError {
					t.Fatalf("pending = %t, error = %v", pending, err)
				}
			},
		)
	}
}
