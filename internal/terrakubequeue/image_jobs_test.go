package terrakubequeue

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	testPublication    = "12345-2"
	testRevision       = "1111111111111111111111111111111111111111"
	testPublicationJob = "29"
)

func TestPublicationUsesWorkspaceTemplateAndDurableIdentity(t *testing.T) {
	client := apiClient{
		BaseURL:      receiptTestAPIURL,
		Organization: canonicalWorkspaceUUID,
		Workspace:    canonicalWorkspaceUUID,
		Template:     canonicalWorkspaceUUID,
		Token:        func(context.Context, string) (string, error) { return "token", nil },
	}
	wantedComment := publicationJobPrefix + testPublication + publicationDelimiter + testRevision
	job := client.job(testRevision)
	job.ID = testPublicationJob
	job.Attributes.Comments = wantedComment
	job.Attributes.Commit = testRevision

	client.Client = &http.Client{
		Transport: receiptTransport(func(req *http.Request) (*http.Response, error) {
			var response []byte

			switch req.Method {
			case http.MethodPost:
				var posted envelope[resource]
				if err := json.NewDecoder(req.Body).Decode(&posted); err != nil {
					t.Fatal(err)
				}

				if posted.Data.Attributes.Comments != wantedComment ||
					posted.Data.Attributes.Template != client.Template ||
					posted.Data.Relationships.Workspace.Data.ID != client.Workspace {
					t.Fatalf("wrong publication job: %+v", posted.Data)
				}

				response, _ = json.Marshal(envelope[resource]{Data: job})
			case http.MethodGet:
				query := req.URL.Query()
				filter := query.Get(jobFilterParameter)
				if !strings.Contains(
					filter,
					publicationJobPrefix,
				) || !strings.Contains(filter, jobFilterWildcard) ||
					!strings.Contains(filter, client.Workspace) ||
					query.Get(jobSortParameter) != jobLatestFirst {
					t.Fatalf("wrong publication query: %q", req.URL)
				}

				response, _ = json.Marshal(envelope[[]resource]{Data: []resource{job}})
			default:
				t.Fatalf("unexpected method %s", req.Method)
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(response))),
			}, nil
		}),
	}

	ctx := t.Context()
	id, err := client.SubmitPublication(ctx, testRevision, testPublication)
	if err != nil || id != testPublicationJob {
		t.Fatalf("submitted %q: %v", id, err)
	}

	latest, err := client.LatestPublication(ctx)
	if err != nil || latest == nil || latest.Revision != testRevision || latest.Result.ID != id {
		t.Fatalf("latest publication %+v: %v", latest, err)
	}

	exists, err := client.HasPublication(ctx, testPublication)
	if err != nil || !exists {
		t.Fatalf("publication lookup returned %t: %v", exists, err)
	}
}
