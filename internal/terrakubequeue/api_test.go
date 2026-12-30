package terrakubequeue

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const (
	canonicalWorkspaceUUID = "abcdef01-2345-4000-8000-abcdef012345"
	expectedTestOrigin     = "https://github.com/example/configuration"
	differentTestOrigin    = "https://github.com/example/other"
	testPromotionBranch    = "terrakube/example"
	unusedCheckout         = "unused-checkout"
	deploymentName         = "example"
	invalidURL             = "https://github.com/example/configuration"
	invalidPath            = "example/.."
	invalidOwnerAndRepo    = "example/a/b"
	retryTestJobID         = "42"
	retryTestCommitSHA     = "0123456789abcdef0123456789abcdef01234567"
	retryTestStepOutput    = "plan succeeded\n"
	retryTestJobBody       = `{"data":{"type":"job","id":"42","attributes":{"status":"completed"}}}`
)

func TestAPIRejectsNoncanonicalUUIDs(t *testing.T) {
	client := apiClient{
		BaseURL:      receiptTestAPIURL,
		Organization: canonicalWorkspaceUUID,
		Workspace:    canonicalWorkspaceUUID,
		Template:     canonicalWorkspaceUUID,
		Token:        func(context.Context, string) (string, error) { return "token", nil },
	}
	if err := client.validate(); err != nil {
		t.Fatal(err)
	}

	for _, value := range []string{
		strings.ToUpper(canonicalWorkspaceUUID),
		strings.ReplaceAll(canonicalWorkspaceUUID, "-", ""),
		"urn:uuid:" + canonicalWorkspaceUUID,
		"{" + canonicalWorkspaceUUID + "}",
		"00000000-0000-0000-0000-00000000000z",
	} {
		client.Workspace = value
		if err := client.validate(); !errors.Is(err, errMissingAPISettings) {
			t.Errorf("validate workspace %q: got %v, want an invalid UUID error", value, err)
		}
	}
}

func TestWorkspaceUsesExpectedRepository(t *testing.T) {
	for _, test := range []struct {
		source string
		want   error
	}{
		{source: expectedTestOrigin},
		{source: expectedTestOrigin + ".git"},
		{source: differentTestOrigin, want: errWorkspaceSource},
	} {
		client := apiClient{
			BaseURL:      receiptTestAPIURL,
			Organization: canonicalWorkspaceUUID,
			Workspace:    canonicalWorkspaceUUID,
			Template:     canonicalWorkspaceUUID,
			Token:        func(context.Context, string) (string, error) { return "token", nil },
			Client: &http.Client{
				Transport: receiptTransport(func(_ *http.Request) (*http.Response, error) {
					body := `{"data":{"type":"workspace","id":"` + canonicalWorkspaceUUID +
						`","attributes":{"branch":"` + testPromotionBranch +
						`","source":"` + test.source + `","defaultTemplate":"` + canonicalWorkspaceUUID +
						`","restrictApplyToConfiguredBranch":true}}}`

					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			},
		}
		if err := client.verifyWorkspace(
			t.Context(),
			testPromotionBranch,
			expectedTestOrigin,
		); !errors.Is(err, test.want) {
			t.Errorf("verify workspace source %s: got %v, want %v", test.source, err, test.want)
		}
	}
}

func TestDeploymentRejectsInvalidRepositoryBeforeOpeningCheckout(t *testing.T) {
	environment := map[string]string{promotionEnvironmentEnv: deploymentName}
	service := NewService(Dependencies{
		Environment: func(key string) string { return environment[key] },
	})
	enabled := true
	entries := []Target{{Name: deploymentName, Environment: deploymentName, Enabled: &enabled}}

	for _, repository := range []string{"", invalidURL, invalidPath, invalidOwnerAndRepo} {
		environment[promotionRepositoryEnv] = repository

		err := service.deploy(t.Context(), deploymentName, unusedCheckout, entries)
		if !errors.Is(err, errPromotionRepository) {
			t.Errorf(
				"run deployment with repository %q: got %v, want invalid repository error",
				repository,
				err,
			)
		}
	}
}

func zeroRetryDelay(int) time.Duration {
	return 0
}

func newRetryTestClient(transport receiptTransport) apiClient {
	return apiClient{
		BaseURL:      receiptTestAPIURL,
		Organization: canonicalWorkspaceUUID,
		Workspace:    canonicalWorkspaceUUID,
		Template:     canonicalWorkspaceUUID,
		Token:        func(context.Context, string) (string, error) { return "token", nil },
		Client:       &http.Client{Transport: transport},
		RetryDelay:   zeroRetryDelay,
	}
}

func TestGetRetriesTransientGatewayErrorsAndSucceeds(t *testing.T) {
	statuses := []int{
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusOK,
	}
	attempts := 0

	client := newRetryTestClient(func(_ *http.Request) (*http.Response, error) {
		status := statuses[attempts]
		attempts++

		body := ""
		if status == http.StatusOK {
			body = retryTestJobBody
		}

		return &http.Response{
			StatusCode: status,
			Status:     http.StatusText(status),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	job, err := client.getJob(t.Context(), retryTestJobID)
	if err != nil {
		t.Fatalf("getJob after transient gateway errors: %v", err)
	}

	if attempts != maxGetAttempts {
		t.Errorf("attempt count = %d, want %d", attempts, maxGetAttempts)
	}

	if job.ID != retryTestJobID || job.Status != reconcile.StatusCompleted {
		t.Errorf("got job %+v, want ID %s with completed status", job, retryTestJobID)
	}
}

func TestGetReturnsErrorWhenAllAttemptsReturnBadGateway(t *testing.T) {
	attempts := 0

	client := newRetryTestClient(func(_ *http.Request) (*http.Response, error) {
		attempts++

		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 Bad Gateway",
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})

	_, err := client.getJob(t.Context(), retryTestJobID)
	if !errors.Is(err, reconcile.ErrQueue) {
		t.Fatalf("getJob error = %v, want %v", err, reconcile.ErrQueue)
	}

	if attempts != maxGetAttempts {
		t.Errorf("attempt count = %d, want %d", attempts, maxGetAttempts)
	}
}

func TestJobSubmissionsReportGitHubActions(t *testing.T) {
	client := newRetryTestClient(func(req *http.Request) (*http.Response, error) {
		var payload struct {
			Data struct {
				Attributes map[string]string `json:"attributes"`
			} `json:"data"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			return nil, err
		}

		if via := payload.Data.Attributes["via"]; via != "GitHub Actions" {
			t.Errorf("%s %s: via = %q, want GitHub Actions", req.Method, req.URL.Path, via)
		}

		return &http.Response{
			StatusCode: http.StatusCreated,
			Body:       io.NopCloser(strings.NewReader(retryTestJobBody)),
		}, nil
	})

	if _, err := client.Submit(t.Context(), retryTestCommitSHA); err != nil {
		t.Fatal(err)
	}

	if _, err := client.SubmitCommit(t.Context(), retryTestCommitSHA); err != nil {
		t.Fatal(err)
	}

	if _, err := client.submitPlanJob(
		t.Context(),
		"pr-42",
		"feature",
		retryTestCommitSHA,
	); err != nil {
		t.Fatal(err)
	}
}

func TestPostDoesNotRetryBadGateway(t *testing.T) {
	attempts := 0

	client := newRetryTestClient(func(_ *http.Request) (*http.Response, error) {
		attempts++

		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 Bad Gateway",
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})

	_, err := client.Submit(t.Context(), retryTestCommitSHA)
	if !errors.Is(err, reconcile.ErrQueue) {
		t.Fatalf("Submit error = %v, want %v", err, reconcile.ErrQueue)
	}

	if attempts != 1 {
		t.Errorf("POST attempt count = %d, want 1", attempts)
	}
}

func TestReadStepOutputRetriesTransientGatewayErrors(t *testing.T) {
	statuses := []int{
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusOK,
	}
	attempts := 0

	client := newRetryTestClient(func(_ *http.Request) (*http.Response, error) {
		status := statuses[attempts]
		attempts++

		body := ""
		if status == http.StatusOK {
			body = retryTestStepOutput
		}

		return &http.Response{
			StatusCode: status,
			Status:     http.StatusText(status),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	output, err := client.readStepOutput(t.Context(), retryTestJobID, canonicalWorkspaceUUID)
	if err != nil {
		t.Fatalf("readStepOutput after transient gateway errors: %v", err)
	}

	if attempts != maxGetAttempts {
		t.Errorf("attempt count = %d, want %d", attempts, maxGetAttempts)
	}

	if output != retryTestStepOutput {
		t.Errorf("output = %q, want %q", output, retryTestStepOutput)
	}
}

func TestDefaultRetryDelayAndContextCancellation(t *testing.T) {
	var client apiClient

	expected := []time.Duration{
		500 * time.Millisecond,
		time.Second,
		2 * time.Second,
	}
	for attempt, want := range expected {
		if got := client.retryDelay(attempt); got != want {
			t.Errorf("retryDelay(%d) = %v, want %v", attempt, got, want)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := waitRetryDelay(ctx, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("waitRetryDelay with canceled context = %v, want %v", err, context.Canceled)
	}
}
