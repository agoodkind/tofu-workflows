package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func commentTestClient(t *testing.T, mock *mockGitHubHTTP) githubClient {
	t.Helper()

	server := httptest.NewServer(mock)
	t.Cleanup(server.Close)

	env := map[string]string{
		githubAuthEnv:   testGitHubToken,
		githubAPIURLEnv: server.URL,
	}

	client, err := newGitHubClient(
		func(key string) string { return env[key] },
		submitTestRepoName,
		server.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}

	return client
}

func TestPlanActionRetry(t *testing.T) {
	mock := newMockGitHubHTTP()
	server := httptest.NewServer(mock)
	defer server.Close()

	dir := t.TempDir()
	event := filepath.Join(dir, "event.json")
	if err := os.WriteFile(
		event,
		[]byte(`{"pull_request":{"number":42,"head":{"sha":"abc"}}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	run := func(mode, attempt, id string) {
		t.Helper()

		cmd := exec.CommandContext(
			t.Context(),
			"node",
			"../../actions/terrakube-plan/comment.cjs",
			mode,
		)
		cmd.Env = []string{
			githubAuthEnv + "=" + testGitHubToken,
			githubAPIURLEnv + "=" + server.URL,
			githubRepositoryEnv + "=" + submitTestRepoName,
			planCommentIDEnv + "=" + id,
			"GITHUB_SERVER_URL=https://github.com",
			"GITHUB_RUN_ID=42",
			"GITHUB_RUN_ATTEMPT=" + attempt,
			"GITHUB_EVENT_PATH=" + event,
			"GITHUB_OUTPUT=" + filepath.Join(dir, "outputs"),
		}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("comment action: %v: %s", err, output)
		}
	}

	comments := func() []mockGitHubComment {
		mock.mu.Lock()
		defer mock.mu.Unlock()

		return slices.Clone(mock.comments)
	}

	run("prepare", "1", "")
	run("prepare", "2", "")

	before := comments()
	if len(before) != 2 {
		t.Fatalf("expected two attempts, got %v", before)
	}

	run("cancelled", "1", fmt.Sprint(before[0].ID))
	run("failed", "1", fmt.Sprint(before[1].ID))

	after := comments()
	if len(after) != 2 || !strings.Contains(after[0].Body, "canceled this run") ||
		after[1].Body != before[1].Body || !strings.Contains(after[1].Body, "/attempts/2") {
		t.Fatalf("unexpected attempt comments: %v", after)
	}
}

func TestPlanCommentContinuations(t *testing.T) {
	mock := newMockGitHubHTTP()
	owner := prepareTestComment(mock, "abc")
	client := commentTestClient(t, mock)
	initial := mock.comments[0]
	comment := planComment{github: client, prNumber: testPRNumber, id: initial.ID, owner: owner}

	pages := []string{planCommentMarker + "\nSummary", "second", "third"}
	if err := comment.publish(t.Context(), pages); err != nil {
		t.Fatal(err)
	}

	if len(mock.comments) != 3 {
		t.Fatalf("expected a summary and two continuation comments, got %v", mock.comments)
	}

	primary, last, middle := mock.comments[0], mock.comments[1], mock.comments[2]
	if !strings.Contains(primary.Body, fmt.Sprintf("(#issuecomment-%d)", middle.ID)) ||
		!strings.Contains(middle.Body, fmt.Sprintf("(#issuecomment-%d)", last.ID)) ||
		!strings.Contains(middle.Body, "second") || !strings.HasSuffix(last.Body, "third") {
		t.Fatalf("unexpected links or plan output: %v", mock.comments)
	}

	// The CLI resumes the original attempt and removes only its obsolete parts.
	mock.comments[0] = initial
	other := mockGitHubComment{
		ID:   201,
		Body: middle.Body,
		User: map[string]string{"login": "reviewer"},
	}
	mainPlan := mockGitHubComment{
		ID:   202,
		User: middle.User,
		Body: strings.Replace(last.Body, "terrakube-plan", "terrakube-main-plan", 1),
	}
	mock.comments = append(mock.comments, other, mainPlan)
	retryOwner := strings.Replace(owner, ":42:1:", ":42:2:", 1)
	mock.comments = append(
		mock.comments,
		mockGitHubComment{
			ID:   203,
			Body: strings.Replace(initial.Body, owner, retryOwner, 1),
		},
	)
	second := planComment{github: client, prNumber: testPRNumber, id: 203, owner: retryOwner}
	if err := second.publish(t.Context(), []string{pages[0], "retry output"}); err != nil {
		t.Fatal(err)
	}

	retry := planComment{github: client, prNumber: testPRNumber, id: initial.ID, owner: owner}
	if err := retry.progress(t.Context(), planConfig{}, "abc", nil); err != nil {
		t.Fatal(err)
	}

	if err := retry.publish(t.Context(), []string{pages[0], "revised"}); err != nil {
		t.Fatal(err)
	}

	if len(mock.comments) != 6 || mock.postCount != 3 ||
		!strings.HasSuffix(mock.comments[5].Body, "retry output") ||
		mock.comments[1].ID != middle.ID || !strings.HasSuffix(mock.comments[1].Body, "revised") ||
		mock.comments[2].Body != other.Body || mock.comments[3].Body != mainPlan.Body {
		t.Fatalf(
			"expected only the original second part to change and the third to disappear: %v",
			mock.comments,
		)
	}
}

func TestCommentSeriesChecksEachMutation(t *testing.T) {
	mock := newMockGitHubHTTP()
	client := commentTestClient(t, mock)

	var series commentSeries

	calls := 0
	guard := func(context.Context) error {
		calls++
		if calls > 1 {
			return errPlanSuperseded
		}

		return nil
	}

	pages := []string{planCommentMarker + "\nSummary", "second", "third"}
	_, err := series.publish(t.Context(), client, testPRNumber, 0, planCommentMarker, pages, guard)
	if !errors.Is(err, errPlanSuperseded) || mock.postCount != 1 {
		t.Fatalf("superseded plan wrote %d comments, error %v", mock.postCount, err)
	}

	_, err = series.publish(
		t.Context(),
		client,
		testPRNumber,
		0,
		planCommentMarker,
		pages[:1],
		guard,
	)
	if !errors.Is(err, errPlanSuperseded) || len(mock.comments) != 1 {
		t.Fatalf("superseded plan changed earlier comments: %v, error %v", mock.comments, err)
	}
}

func TestMainPlanContinuationUpdates(t *testing.T) {
	mock := newMockGitHubHTTP()
	client := commentTestClient(t, mock)

	var series commentSeries

	pages := []string{mainPlanMarker + "\nSummary", "second"}
	id, err := series.publish(t.Context(), client, testPRNumber, 0, mainPlanMarker, pages, nil)
	if err != nil {
		t.Fatal(err)
	}

	requests := mock.listCommentsReq
	if _, err := series.publish(
		t.Context(),
		client,
		testPRNumber,
		id,
		mainPlanMarker,
		pages,
		nil,
	); err != nil {
		t.Fatal(err)
	}

	if mock.listCommentsReq != requests || mock.patchCount != 0 || mock.postCount != 2 {
		t.Fatal("unchanged progress caused extra GitHub requests")
	}

	if _, err := series.publish(
		t.Context(),
		client,
		testPRNumber,
		id,
		mainPlanMarker,
		pages[:1],
		nil,
	); err != nil {
		t.Fatal(err)
	}

	if len(mock.comments) != 1 || mock.comments[0].ID != id || mock.comments[0].Body != pages[0] {
		t.Fatalf(
			"expected only the original primary comment without a continuation link: %v",
			mock.comments,
		)
	}
}
