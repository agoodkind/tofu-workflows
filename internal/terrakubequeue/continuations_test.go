package terrakubequeue

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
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

	// The next workflow run replaces the primary body before the CLI starts.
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
	retry := planComment{github: client, prNumber: testPRNumber, id: initial.ID, owner: owner}
	if err := retry.progress(t.Context(), planConfig{}, "abc", nil); err != nil {
		t.Fatal(err)
	}

	if err := retry.publish(t.Context(), []string{pages[0], "revised"}); err != nil {
		t.Fatal(err)
	}

	if len(mock.comments) != 4 || mock.postCount != 2 ||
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
