package terrakubequeue

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	releaseTestOwner      = "org"
	releaseTestRepoName   = "configs"
	releaseTestRepository = releaseTestOwner + "/" + releaseTestRepoName
	releaseTestSourceRepo = "org/sample-app"
	releaseTestCommitA    = "1111111111111111111111111111111111111111"
	releaseTestCommitB    = "2222222222222222222222222222222222222222"
	releaseTestBaseSHA    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	releaseTestOldPRSHA   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	releaseTestMergedSHA  = "cccccccccccccccccccccccccccccccccccccccc"
	releaseTestWorkspaceA = "11111111-1111-4000-8000-111111111111"
	releaseTestWorkspaceB = "22222222-2222-4000-8000-222222222222"
	releaseTestWorkspaceC = "33333333-3333-4000-8000-333333333333"
	releaseTestWorkspaceD = "44444444-4444-4000-8000-444444444444"
)

type mockReleaseFile struct {
	content string
	sha     string
}

type mockReleaseUpdateCall struct {
	path      string
	branch    string
	sha       string
	message   string
	content   string
	hasAuthor bool
}

type mockReleaseRefUpdateCall struct {
	branch string
	sha    string
	force  bool
}

type mockReleasePR struct {
	number int
	title  string
	head   string
	base   string
	body   string
	state  string
}

type mockReleaseGitHub struct {
	mu               sync.Mutex
	expectedToken    string
	owner            string
	repo             string
	branches         map[string]string
	nonFFBranches    map[string]bool
	files            map[string]map[string]mockReleaseFile
	pulls            []mockReleasePR
	nextPRNumber     int
	nextBlobCounter  int
	updateFileCalls  []mockReleaseUpdateCall
	createRefCalls   []string
	updateRefCalls   []mockReleaseRefUpdateCall
	createPRCalls    []mockReleasePR
	listPRCalls      int
	failGetContents  int
	failUpdateFile   int
	failGetRef       int
	failCreateRef    int
	failUpdateRef    int
	failListPRs      int
	failCreatePR     int
	missingFilePaths map[string]bool
}

func newMockReleaseGitHub() *mockReleaseGitHub {
	return &mockReleaseGitHub{
		expectedToken:    testGitHubToken,
		owner:            releaseTestOwner,
		repo:             releaseTestRepoName,
		branches:         map[string]string{"main": releaseTestBaseSHA},
		nonFFBranches:    map[string]bool{},
		files:            map[string]map[string]mockReleaseFile{},
		nextPRNumber:     10,
		missingFilePaths: map[string]bool{},
	}
}

func (m *mockReleaseGitHub) setFile(branch, filePath, content, sha string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.files[branch] == nil {
		m.files[branch] = map[string]mockReleaseFile{}
	}

	m.files[branch][filePath] = mockReleaseFile{content: content, sha: sha}
}

func (m *mockReleaseGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+m.expectedToken {
		http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)

		return
	}

	repoPrefix := fmt.Sprintf("/repos/%s/%s", m.owner, m.repo)
	if !strings.HasPrefix(r.URL.Path, repoPrefix) {
		http.NotFound(w, r)

		return
	}

	subPath := strings.TrimPrefix(r.URL.Path, repoPrefix)
	switch {
	case strings.HasPrefix(subPath, "/contents/"):
		m.handleContents(w, r, strings.TrimPrefix(subPath, "/contents/"))
	case strings.HasPrefix(subPath, "/git/ref/heads/"):
		m.handleGetRef(w, r, strings.TrimPrefix(subPath, "/git/ref/heads/"))
	case subPath == "/git/refs" && r.Method == http.MethodPost:
		m.handleCreateRef(w, r)
	case strings.HasPrefix(subPath, "/git/refs/heads/") && r.Method == http.MethodPatch:
		m.handleUpdateRef(w, r, strings.TrimPrefix(subPath, "/git/refs/heads/"))
	case subPath == "/pulls" && r.Method == http.MethodGet:
		m.handleListPRs(w, r)
	case subPath == "/pulls" && r.Method == http.MethodPost:
		m.handleCreatePR(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (m *mockReleaseGitHub) handleContents(
	w http.ResponseWriter,
	r *http.Request,
	filePath string,
) {
	if r.Method == http.MethodGet {
		if m.failGetContents != 0 {
			http.Error(w, `{"message":"get contents failed"}`, m.failGetContents)

			return
		}

		ref := r.URL.Query().Get("ref")
		if m.missingFilePaths[ref+":"+filePath] {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)

			return
		}

		file, ok := m.files[ref][filePath]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)

			return
		}

		encoded := base64.StdEncoding.EncodeToString([]byte(file.content))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":     "file",
			"encoding": "base64",
			"path":     filePath,
			"sha":      file.sha,
			"content":  encoded,
		})

		return
	}

	if r.Method == http.MethodPut {
		if m.failUpdateFile != 0 {
			http.Error(w, `{"message":"update file failed"}`, m.failUpdateFile)

			return
		}

		var body struct {
			Message   string         `json:"message"`
			Content   string         `json:"content"`
			SHA       string         `json:"sha"`
			Branch    string         `json:"branch"`
			Author    map[string]any `json:"author"`
			Committer map[string]any `json:"committer"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, `{"message":"bad json"}`, http.StatusBadRequest)

			return
		}

		decoded, err := base64.StdEncoding.DecodeString(body.Content)
		if err != nil {
			http.Error(w, `{"message":"bad base64"}`, http.StatusBadRequest)

			return
		}

		existing, ok := m.files[body.Branch][filePath]
		if !ok || existing.sha != body.SHA {
			http.Error(w, `{"message":"sha mismatch"}`, http.StatusConflict)

			return
		}

		m.nextBlobCounter++
		newSHA := fmt.Sprintf("blob-sha-%d", m.nextBlobCounter)
		m.files[body.Branch][filePath] = mockReleaseFile{
			content: string(decoded),
			sha:     newSHA,
		}
		m.branches[body.Branch] = fmt.Sprintf("commit-sha-%d", m.nextBlobCounter)
		m.nonFFBranches[body.Branch] = true
		m.updateFileCalls = append(
			m.updateFileCalls,
			mockReleaseUpdateCall{
				path:      filePath,
				branch:    body.Branch,
				sha:       body.SHA,
				message:   body.Message,
				content:   string(decoded),
				hasAuthor: body.Author != nil || body.Committer != nil,
			},
		)

		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": map[string]any{"path": filePath, "sha": newSHA},
			"commit":  map[string]any{"sha": m.branches[body.Branch]},
		})

		return
	}

	http.Error(w, `{"message":"method not allowed"}`, http.StatusMethodNotAllowed)
}

func (m *mockReleaseGitHub) handleGetRef(w http.ResponseWriter, r *http.Request, branch string) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"message":"method not allowed"}`, http.StatusMethodNotAllowed)

		return
	}

	if m.failGetRef != 0 {
		http.Error(w, `{"message":"get ref failed"}`, m.failGetRef)

		return
	}

	sha, ok := m.branches[branch]
	if !ok {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)

		return
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"ref":    "refs/heads/" + branch,
		"object": map[string]any{"sha": sha, "type": "commit"},
	})
}

func (m *mockReleaseGitHub) handleCreateRef(w http.ResponseWriter, r *http.Request) {
	if m.failCreateRef != 0 {
		http.Error(w, `{"message":"create ref failed"}`, m.failCreateRef)

		return
	}

	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"message":"bad json"}`, http.StatusBadRequest)

		return
	}

	branch, ok := strings.CutPrefix(body.Ref, "refs/heads/")
	if !ok {
		http.Error(w, `{"message":"invalid ref"}`, http.StatusUnprocessableEntity)

		return
	}

	if _, exists := m.branches[branch]; exists {
		http.Error(w, `{"message":"Reference already exists"}`, http.StatusUnprocessableEntity)

		return
	}

	m.branches[branch] = body.SHA
	m.nonFFBranches[branch] = false
	m.copyBranchFilesForSHA(branch, body.SHA)
	m.createRefCalls = append(m.createRefCalls, branch)

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ref":    body.Ref,
		"object": map[string]any{"sha": body.SHA, "type": "commit"},
	})
}

func (m *mockReleaseGitHub) handleUpdateRef(w http.ResponseWriter, r *http.Request, branch string) {
	if m.failUpdateRef != 0 {
		http.Error(w, `{"message":"update ref failed"}`, m.failUpdateRef)

		return
	}

	var body struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"message":"bad json"}`, http.StatusBadRequest)

		return
	}

	m.updateRefCalls = append(
		m.updateRefCalls,
		mockReleaseRefUpdateCall{
			branch: branch,
			sha:    body.SHA,
			force:  body.Force,
		},
	)

	if _, exists := m.branches[branch]; !exists {
		http.Error(w, `{"message":"Reference does not exist"}`, http.StatusUnprocessableEntity)

		return
	}

	if !body.Force && m.nonFFBranches[branch] {
		http.Error(w, `{"message":"Update is not a fast forward"}`, http.StatusUnprocessableEntity)

		return
	}

	m.branches[branch] = body.SHA
	m.nonFFBranches[branch] = false
	m.copyBranchFilesForSHA(branch, body.SHA)

	_ = json.NewEncoder(w).Encode(map[string]any{
		"ref":    "refs/heads/" + branch,
		"object": map[string]any{"sha": body.SHA, "type": "commit"},
	})
}

func (m *mockReleaseGitHub) copyBranchFilesForSHA(destBranch, sha string) {
	for srcBranch, srcSHA := range m.branches {
		if srcBranch == destBranch || srcSHA != sha {
			continue
		}

		copied := make(map[string]mockReleaseFile, len(m.files[srcBranch]))
		for path, file := range m.files[srcBranch] {
			copied[path] = file
		}

		m.files[destBranch] = copied

		return
	}
}

func (m *mockReleaseGitHub) handleListPRs(w http.ResponseWriter, r *http.Request) {
	if m.failListPRs != 0 {
		http.Error(w, `{"message":"list pulls failed"}`, m.failListPRs)

		return
	}

	m.listPRCalls++
	state := r.URL.Query().Get("state")
	head := r.URL.Query().Get("head")
	base := r.URL.Query().Get("base")

	matching := []map[string]any{}

	for _, pr := range m.pulls {
		if state != "" && pr.state != state {
			continue
		}

		if head != "" && m.owner+":"+pr.head != head {
			continue
		}

		if base != "" && pr.base != base {
			continue
		}

		matching = append(
			matching,
			map[string]any{
				"number": pr.number,
				"title":  pr.title,
				"state":  pr.state,
				"body":   pr.body,
			},
		)
	}

	_ = json.NewEncoder(w).Encode(matching)
}

func (m *mockReleaseGitHub) handleCreatePR(w http.ResponseWriter, r *http.Request) {
	if m.failCreatePR != 0 {
		http.Error(w, `{"message":"create pull failed"}`, m.failCreatePR)

		return
	}

	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Body  string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"message":"bad json"}`, http.StatusBadRequest)

		return
	}

	pr := mockReleasePR{
		number: m.nextPRNumber,
		title:  body.Title,
		head:   body.Head,
		base:   body.Base,
		body:   body.Body,
		state:  "open",
	}
	m.nextPRNumber++
	m.pulls = append(m.pulls, pr)
	m.createPRCalls = append(m.createPRCalls, pr)

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"number": pr.number,
		"title":  pr.title,
		"state":  pr.state,
		"body":   pr.body,
	})
}

func createReleaseTestRepo(
	t *testing.T,
	branch string,
	enrollmentsJSON string,
	roots []string,
) string {
	t.Helper()

	dir := t.TempDir()
	repo, err := git.PlainInitWithOptions(
		dir,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{
				DefaultBranch: plumbing.NewBranchReferenceName(branch),
			},
		},
	)
	if err != nil {
		t.Fatalf("init test repo: %v", err)
	}

	writeFile := func(relPath, content string) {
		t.Helper()

		full := filepath.Join(dir, relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", relPath, err)
		}

		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", relPath, err)
		}
	}

	writeFile(registryPath, enrollmentsJSON)

	for _, root := range roots {
		writeFile(filepath.Join(root, "main.tf"), "terraform {}\n")
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}

	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatalf("add files: %v", err)
	}

	hash, err := wt.Commit(
		"Initial enrollments",
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Release Test",
				Email: "release@example.invalid",
				When:  time.Unix(0, 0),
			},
		},
	)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}

	remoteRef := plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName(git.DefaultRemoteName, branch),
		hash,
	)
	if err := repo.Storer.SetReference(remoteRef); err != nil {
		t.Fatalf("set origin/%s ref: %v", branch, err)
	}

	return dir
}

func makeReleaseTestEnrollments(t *testing.T, deployments []Target) string {
	t.Helper()

	normalized := make([]Target, len(deployments))
	for i, entry := range deployments {
		if entry.DependsOn == nil {
			entry.DependsOn = []string{}
		}

		normalized[i] = entry
	}

	catalog := registry{
		Version: 1,
		Apps: []application{
			{
				Name:        "sample-app",
				Repository:  releaseTestSourceRepo,
				Deployments: normalized,
			},
		},
	}

	data, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("marshal test enrollments: %v", err)
	}

	return string(data)
}

func testDigest(hexChar string) string {
	return "sha256:" + strings.Repeat(hexChar, 64)
}

func newReleaseTestService(apiURL string, extraEnv map[string]string) Service {
	envMap := map[string]string{
		githubAuthEnv:   testGitHubToken,
		githubAPIURLEnv: apiURL,
	}

	for key, value := range extraEnv {
		envMap[key] = value
	}

	return NewService(Dependencies{
		Environment: func(key string) string { return envMap[key] },
		HTTPClient:  http.DefaultClient,
	})
}

func TestUpdateReleaseDirectCommitAndIdempotentSkip(t *testing.T) {
	enabled := true
	manifestPath := "opentofu/sample/qa/release.json"
	repoDir := createReleaseTestRepo(
		t,
		"main",
		makeReleaseTestEnrollments(
			t,
			[]Target{
				{
					Name:            "sample-qa",
					Root:            "opentofu/sample/qa",
					WorkspaceID:     releaseTestWorkspaceA,
					Enabled:         &enabled,
					Shared:          []string{},
					ReleaseManifest: manifestPath,
					ReleaseMode:     "direct",
				},
			},
		),
		[]string{"opentofu/sample/qa"},
	)

	mock := newMockReleaseGitHub()
	mock.setFile(
		"main",
		manifestPath,
		"{\n  \"commit\": \"0000000000000000000000000000000000000000\"\n}\n",
		"initial-blob",
	)

	server := httptest.NewServer(mock)
	defer server.Close()

	service := newReleaseTestService(server.URL, nil)
	digests := map[string]string{
		"worker_digest": testDigest("b"),
		"api_digest":    testDigest("a"),
	}
	req := ReleaseUpdateRequest{
		Directory:        repoDir,
		Repository:       releaseTestRepository,
		Branch:           "main",
		SourceRepository: strings.ToUpper(releaseTestSourceRepo),
		Commit:           releaseTestCommitA,
		Digests:          digests,
	}

	if err := service.UpdateRelease(t.Context(), req); err != nil {
		t.Fatalf("first UpdateRelease: %v", err)
	}

	if len(mock.updateFileCalls) != 1 {
		t.Fatalf("expected 1 UpdateFile call, got %d", len(mock.updateFileCalls))
	}

	call := mock.updateFileCalls[0]
	wantContent := "{\n" +
		"  \"api_digest\": \"" + testDigest("a") + "\",\n" +
		"  \"commit\": \"" + releaseTestCommitA + "\",\n" +
		"  \"worker_digest\": \"" + testDigest("b") + "\"\n" +
		"}\n"

	if call.path != manifestPath || call.branch != "main" || call.sha != "initial-blob" {
		t.Fatalf("unexpected UpdateFile target: %+v", call)
	}

	if call.message != "Update sample-qa release to 1111111" {
		t.Fatalf("commit message = %q, want Update sample-qa release to 1111111", call.message)
	}

	if call.content != wantContent {
		t.Fatalf("manifest content:\n%s\nwant:\n%s", call.content, wantContent)
	}

	if call.hasAuthor {
		t.Fatal("UpdateFile must omit author and committer so GitHub App commits remain signed")
	}

	// Second run with the same commit and digests must skip without committing.
	if err := service.UpdateRelease(t.Context(), req); err != nil {
		t.Fatalf("second UpdateRelease: %v", err)
	}

	if len(mock.updateFileCalls) != 1 {
		t.Fatalf(
			"expected idempotent skip with 1 total UpdateFile call, got %d",
			len(mock.updateFileCalls),
		)
	}
}

func TestUpdateReleasePullRequestCreateReuseAndFastForward(t *testing.T) {
	enabled := true
	manifestPath := "opentofu/sample/prod/release.json"
	repoDir := createReleaseTestRepo(
		t,
		"main",
		makeReleaseTestEnrollments(
			t,
			[]Target{
				{
					Name:            "sample-prod",
					Root:            "opentofu/sample/prod",
					WorkspaceID:     releaseTestWorkspaceA,
					Enabled:         &enabled,
					Shared:          []string{},
					ReleaseManifest: manifestPath,
					ReleaseMode:     "pull-request",
				},
			},
		),
		[]string{"opentofu/sample/prod"},
	)

	mock := newMockReleaseGitHub()
	mock.setFile(
		"main",
		manifestPath,
		"{\n  \"commit\": \"0000000000000000000000000000000000000000\"\n}\n",
		"main-blob-1",
	)

	server := httptest.NewServer(mock)
	defer server.Close()

	service := newReleaseTestService(server.URL, nil)
	reqA := ReleaseUpdateRequest{
		Directory:        repoDir,
		Repository:       releaseTestRepository,
		Branch:           "main",
		SourceRepository: releaseTestSourceRepo,
		Commit:           releaseTestCommitA,
		Digests:          map[string]string{"app_digest": testDigest("a")},
	}

	// 1. First run creates branch release/sample-prod, commits manifest, and opens PR.
	if err := service.UpdateRelease(t.Context(), reqA); err != nil {
		t.Fatalf("first PR UpdateRelease: %v", err)
	}

	if len(mock.createRefCalls) != 1 || mock.createRefCalls[0] != "release/sample-prod" {
		t.Fatalf("createRefCalls = %v, want [release/sample-prod]", mock.createRefCalls)
	}

	if len(mock.updateFileCalls) != 1 || mock.updateFileCalls[0].branch != "release/sample-prod" {
		t.Fatalf("updateFileCalls = %+v", mock.updateFileCalls)
	}

	if len(mock.createPRCalls) != 1 {
		t.Fatalf("expected 1 PR created, got %d", len(mock.createPRCalls))
	}

	pr := mock.createPRCalls[0]
	if pr.head != "release/sample-prod" || pr.base != "main" ||
		pr.title != "Update sample-prod release to 1111111" {
		t.Fatalf("unexpected created PR: %+v", pr)
	}

	// 2. Re-running with the exact same commit skips commit and force push and reuses open PR.
	if err := service.UpdateRelease(t.Context(), reqA); err != nil {
		t.Fatalf("idempotent PR UpdateRelease: %v", err)
	}

	if len(mock.updateFileCalls) != 1 {
		t.Fatalf(
			"expected no additional UpdateFile call on idempotent PR rerun, got %d",
			len(mock.updateFileCalls),
		)
	}

	if len(mock.createPRCalls) != 1 {
		t.Fatalf(
			"expected open PR reuse without creating another PR, got %d",
			len(mock.createPRCalls),
		)
	}

	for _, call := range mock.updateRefCalls {
		if call.force {
			t.Fatalf("expected no force UpdateRef on idempotent PR rerun: %+v", mock.updateRefCalls)
		}
	}

	// 3. A newer commit resets release/sample-prod to main HEAD, commits new manifest, and reuses the open PR.
	reqB := ReleaseUpdateRequest{
		Directory:        repoDir,
		Repository:       releaseTestRepository,
		Branch:           "main",
		SourceRepository: releaseTestSourceRepo,
		Commit:           releaseTestCommitB,
		Digests:          map[string]string{"app_digest": testDigest("b")},
	}
	if err := service.UpdateRelease(t.Context(), reqB); err != nil {
		t.Fatalf("superseding PR UpdateRelease: %v", err)
	}

	if len(mock.updateFileCalls) != 2 {
		t.Fatalf("expected 2 total UpdateFile calls, got %d", len(mock.updateFileCalls))
	}

	if mock.updateFileCalls[1].message != "Update sample-prod release to 2222222" {
		t.Fatalf("second commit message = %q", mock.updateFileCalls[1].message)
	}

	if len(mock.createPRCalls) != 1 {
		t.Fatalf("expected existing open PR to be reused, got %d PRs", len(mock.createPRCalls))
	}

	// 4. Simulate previous PR merged (no open PR, stale release/sample-prod branch is an ancestor of main).
	mock.mu.Lock()
	mock.pulls[0].state = "closed"
	mock.branches["main"] = releaseTestMergedSHA
	mock.nonFFBranches["release/sample-prod"] = false
	mock.files["main"][manifestPath] = mockReleaseFile{
		content: mock.files["release/sample-prod"][manifestPath].content,
		sha:     "main-blob-2",
	}
	mock.mu.Unlock()

	// When main already matches reqB, no branch or PR calls happen.
	prevListCalls := mock.listPRCalls
	if err := service.UpdateRelease(t.Context(), reqB); err != nil {
		t.Fatalf("skip on matching main: %v", err)
	}

	if mock.listPRCalls != prevListCalls {
		t.Fatal("expected no PR list calls when main already matches target manifest")
	}

	// Now a new release arrives after merge: fast-forwards release/sample-prod and opens a new PR.
	if err := service.UpdateRelease(t.Context(), reqA); err != nil {
		t.Fatalf("post-merge PR UpdateRelease: %v", err)
	}

	if len(mock.createPRCalls) != 2 {
		t.Fatalf("expected second PR opened after merge, got %d", len(mock.createPRCalls))
	}
}

func TestUpdateReleaseOpensMissingPRWhenBranchAlreadyMatches(t *testing.T) {
	enabled := true
	manifestPath := "opentofu/sample/prod/release.json"
	repoDir := createReleaseTestRepo(
		t,
		"main",
		makeReleaseTestEnrollments(
			t,
			[]Target{
				{
					Name:            "sample-prod",
					Root:            "opentofu/sample/prod",
					WorkspaceID:     releaseTestWorkspaceA,
					Enabled:         &enabled,
					Shared:          []string{},
					ReleaseManifest: manifestPath,
					ReleaseMode:     "pull-request",
				},
			},
		),
		[]string{"opentofu/sample/prod"},
	)

	targetJSON, err := renderReleaseManifest(
		releaseTestCommitA,
		map[string]string{"app_digest": testDigest("a")},
	)
	if err != nil {
		t.Fatalf("render manifest: %v", err)
	}

	mock := newMockReleaseGitHub()
	mock.setFile(
		"main",
		manifestPath,
		"{\n  \"commit\": \"0000000000000000000000000000000000000000\"\n}\n",
		"main-blob",
	)
	mock.branches["release/sample-prod"] = releaseTestOldPRSHA
	mock.nonFFBranches["release/sample-prod"] = true
	mock.setFile("release/sample-prod", manifestPath, string(targetJSON), "pr-blob")

	server := httptest.NewServer(mock)
	defer server.Close()

	service := newReleaseTestService(server.URL, nil)
	if err := service.UpdateRelease(
		t.Context(),
		ReleaseUpdateRequest{
			Directory:        repoDir,
			Repository:       releaseTestRepository,
			Branch:           "main",
			SourceRepository: releaseTestSourceRepo,
			Commit:           releaseTestCommitA,
			Digests:          map[string]string{"app_digest": testDigest("a")},
		},
	); err != nil {
		t.Fatalf("UpdateRelease: %v", err)
	}

	if len(mock.updateFileCalls) != 0 {
		t.Fatalf(
			"expected 0 UpdateFile calls when PR branch already matches, got %d",
			len(mock.updateFileCalls),
		)
	}

	if len(mock.createPRCalls) != 1 {
		t.Fatalf("expected 1 PR created when none was open, got %d", len(mock.createPRCalls))
	}
}

func TestUpdateReleaseMixedDeploymentsAndCustomBranch(t *testing.T) {
	enabled := true
	disabled := false
	qaManifest := "opentofu/sample/qa/release.json"
	prodManifest := "opentofu/sample/prod/release.json"
	disabledManifest := "opentofu/sample/staging/release.json"

	repoDir := createReleaseTestRepo(
		t,
		"release-base",
		makeReleaseTestEnrollments(
			t,
			[]Target{
				{
					Name:            "sample-qa",
					Root:            "opentofu/sample/qa",
					WorkspaceID:     releaseTestWorkspaceA,
					Enabled:         &enabled,
					Shared:          []string{},
					ReleaseManifest: qaManifest,
					ReleaseMode:     "direct",
				},
				{
					Name:            "sample-prod",
					Root:            "opentofu/sample/prod",
					WorkspaceID:     releaseTestWorkspaceB,
					Enabled:         &enabled,
					Shared:          []string{},
					ReleaseManifest: prodManifest,
					ReleaseMode:     "pull-request",
				},
				{
					Name:            "sample-staging",
					Root:            "opentofu/sample/staging",
					WorkspaceID:     releaseTestWorkspaceC,
					Enabled:         &disabled,
					Shared:          []string{},
					ReleaseManifest: disabledManifest,
					ReleaseMode:     "direct",
				},
				{
					Name:        "sample-infra",
					Root:        "opentofu/sample/infra",
					WorkspaceID: releaseTestWorkspaceD,
					Enabled:     &enabled,
					Shared:      []string{},
				},
			},
		),
		[]string{
			"opentofu/sample/qa",
			"opentofu/sample/prod",
			"opentofu/sample/staging",
			"opentofu/sample/infra",
		},
	)

	mock := newMockReleaseGitHub()
	mock.branches["release-base"] = releaseTestBaseSHA
	mock.setFile("release-base", qaManifest, "{}\n", "qa-blob")
	mock.setFile("release-base", prodManifest, "{}\n", "prod-blob")
	mock.setFile("release-base", disabledManifest, "{}\n", "staging-blob")

	server := httptest.NewServer(mock)
	defer server.Close()

	// Resolve relative directory "." against GITHUB_WORKSPACE and repository from GITHUB_REPOSITORY.
	service := newReleaseTestService(
		server.URL,
		map[string]string{
			githubWorkspaceEnv:  repoDir,
			githubRepositoryEnv: releaseTestRepository,
		},
	)

	if err := service.UpdateRelease(
		t.Context(),
		ReleaseUpdateRequest{
			Directory:        ".",
			Branch:           "release-base",
			SourceRepository: releaseTestSourceRepo,
			Commit:           releaseTestCommitA,
			Digests:          map[string]string{"app_digest": testDigest("a")},
		},
	); err != nil {
		t.Fatalf("mixed UpdateRelease: %v", err)
	}

	if len(mock.updateFileCalls) != 2 {
		t.Fatalf(
			"expected 2 UpdateFile calls (qa + prod), got %d: %+v",
			len(mock.updateFileCalls),
			mock.updateFileCalls,
		)
	}

	if mock.updateFileCalls[0].path != qaManifest ||
		mock.updateFileCalls[0].branch != "release-base" {
		t.Fatalf("unexpected direct call: %+v", mock.updateFileCalls[0])
	}

	if mock.updateFileCalls[1].path != prodManifest ||
		mock.updateFileCalls[1].branch != "release/sample-prod" {
		t.Fatalf("unexpected PR call: %+v", mock.updateFileCalls[1])
	}

	if len(mock.createPRCalls) != 1 || mock.createPRCalls[0].base != "release-base" {
		t.Fatalf("unexpected PRs: %+v", mock.createPRCalls)
	}
}

func TestUpdateReleaseRejectsInvalidInputsAndEnrollments(t *testing.T) {
	enabled := true
	disabled := false
	repoDir := createReleaseTestRepo(
		t,
		"main",
		makeReleaseTestEnrollments(
			t,
			[]Target{
				{
					Name:            "sample-disabled",
					Root:            "opentofu/sample/disabled",
					WorkspaceID:     releaseTestWorkspaceA,
					Enabled:         &disabled,
					Shared:          []string{},
					ReleaseManifest: "opentofu/sample/disabled/release.json",
					ReleaseMode:     "direct",
				},
				{
					Name:        "sample-no-manifest",
					Root:        "opentofu/sample/no-manifest",
					WorkspaceID: releaseTestWorkspaceB,
					Enabled:     &enabled,
					Shared:      []string{},
				},
			},
		),
		[]string{"opentofu/sample/disabled", "opentofu/sample/no-manifest"},
	)

	validDigests := map[string]string{"app_digest": testDigest("a")}
	service := newReleaseTestService("https://api.github.invalid", nil)

	for _, tc := range []struct {
		name    string
		service Service
		req     ReleaseUpdateRequest
		wantErr error
	}{
		{
			name:    "invalid source repository",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: "not-a-repo",
				Commit:           releaseTestCommitA,
				Digests:          validDigests,
			},
			wantErr: errInvalidSourceRepository,
		},
		{
			name:    "invalid target repository",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       "bad",
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          validDigests,
			},
			wantErr: errInvalidReleaseRepository,
		},
		{
			name:    "invalid branch",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				Branch:           "../main",
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          validDigests,
			},
			wantErr: errReleaseBranch,
		},
		{
			name:    "short commit",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           "1111111",
				Digests:          validDigests,
			},
			wantErr: errInvalidReleaseCommit,
		},
		{
			name:    "uppercase commit",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           strings.Repeat("A", 40),
				Digests:          validDigests,
			},
			wantErr: errInvalidReleaseCommit,
		},
		{
			name:    "empty digests",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          map[string]string{},
			},
			wantErr: errEmptyReleaseDigests,
		},
		{
			name:    "reserved commit digest key",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          map[string]string{"commit": testDigest("a")},
			},
			wantErr: errInvalidDigestKey,
		},
		{
			name:    "invalid digest key format",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          map[string]string{"App-Digest": testDigest("a")},
			},
			wantErr: errInvalidDigestKey,
		},
		{
			name:    "invalid digest value",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          map[string]string{"app_digest": "sha256:not-valid"},
			},
			wantErr: errInvalidDigestValue,
		},
		{
			name:    "unknown source repository",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: "org/unknown",
				Commit:           releaseTestCommitA,
				Digests:          validDigests,
			},
			wantErr: errReleaseAppNotFound,
		},
		{
			name:    "only disabled or non-release deployments",
			service: service,
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          validDigests,
			},
			wantErr: errReleaseNoDeployments,
		},
		{
			name:    "missing github token",
			service: NewService(Dependencies{Environment: func(string) string { return "" }}),
			req: ReleaseUpdateRequest{
				Directory:        repoDir,
				Repository:       releaseTestRepository,
				SourceRepository: releaseTestSourceRepo,
				Commit:           releaseTestCommitA,
				Digests:          validDigests,
			},
			wantErr: errReleaseNoDeployments,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				err := tc.service.UpdateRelease(t.Context(), tc.req)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got error %v, want %v", err, tc.wantErr)
				}
			},
		)
	}
}

func TestParseReleaseDigests(t *testing.T) {
	validJSON := `{"app_digest":"` + testDigest("a") + `","worker_digest":"` + testDigest(
		"f",
	) + `"}`
	parsed, err := ParseReleaseDigests(validJSON)
	if err != nil {
		t.Fatalf("ParseReleaseDigests valid: %v", err)
	}

	if len(parsed) != 2 || parsed["app_digest"] != testDigest("a") {
		t.Fatalf("parsed = %+v", parsed)
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty string", ""},
		{"empty object", "{}"},
		{"null", "null"},
		{"array", "[]"},
		{"non-string value", `{"app_digest": 123}`},
		{"null value", `{"app_digest": null}`},
		{
			"duplicate key",
			`{"app_digest":"` + testDigest("a") + `","app_digest":"` + testDigest("b") + `"}`,
		},
		{"commit key", `{"commit":"` + testDigest("a") + `"}`},
		{"uppercase digest", `{"app_digest":"sha256:` + strings.Repeat("A", 64) + `"}`},
		{"leading digit key", `{"1digest":"` + testDigest("a") + `"}`},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				if _, err := ParseReleaseDigests(tc.raw); err == nil {
					t.Fatalf("expected error for %s (%q)", tc.name, tc.raw)
				}
			},
		)
	}
}

func TestUpdateReleaseGitHubAPIErrors(t *testing.T) {
	enabled := true
	manifestPath := "opentofu/sample/prod/release.json"
	repoDir := createReleaseTestRepo(
		t,
		"main",
		makeReleaseTestEnrollments(
			t,
			[]Target{
				{
					Name:            "sample-prod",
					Root:            "opentofu/sample/prod",
					WorkspaceID:     releaseTestWorkspaceA,
					Enabled:         &enabled,
					Shared:          []string{},
					ReleaseManifest: manifestPath,
					ReleaseMode:     "pull-request",
				},
			},
		),
		[]string{"opentofu/sample/prod"},
	)

	directRepoDir := createReleaseTestRepo(
		t,
		"main",
		makeReleaseTestEnrollments(
			t,
			[]Target{
				{
					Name:            "sample-qa",
					Root:            "opentofu/sample/qa",
					WorkspaceID:     releaseTestWorkspaceA,
					Enabled:         &enabled,
					Shared:          []string{},
					ReleaseManifest: "opentofu/sample/qa/release.json",
					ReleaseMode:     "direct",
				},
			},
		),
		[]string{"opentofu/sample/qa"},
	)

	for _, tc := range []struct {
		name      string
		dir       string
		configure func(*mockReleaseGitHub)
	}{
		{
			name: "missing manifest on branch",
			dir:  directRepoDir,
			configure: func(_ *mockReleaseGitHub) {
			},
		},
		{
			name: "get contents 500",
			dir:  directRepoDir,
			configure: func(m *mockReleaseGitHub) {
				m.failGetContents = http.StatusInternalServerError
			},
		},
		{
			name: "direct update file 500",
			dir:  directRepoDir,
			configure: func(m *mockReleaseGitHub) {
				m.setFile("main", "opentofu/sample/qa/release.json", "{}\n", "blob-1")
				m.failUpdateFile = http.StatusInternalServerError
			},
		},
		{
			name: "missing base branch ref",
			dir:  repoDir,
			configure: func(m *mockReleaseGitHub) {
				m.setFile("main", manifestPath, "{}\n", "blob-1")
				delete(m.branches, "main")
			},
		},
		{
			name: "get ref 500",
			dir:  repoDir,
			configure: func(m *mockReleaseGitHub) {
				m.setFile("main", manifestPath, "{}\n", "blob-1")
				m.failGetRef = http.StatusInternalServerError
			},
		},
		{
			name: "create ref 500",
			dir:  repoDir,
			configure: func(m *mockReleaseGitHub) {
				m.setFile("main", manifestPath, "{}\n", "blob-1")
				m.failCreateRef = http.StatusInternalServerError
			},
		},
		{
			name: "update ref 500",
			dir:  repoDir,
			configure: func(m *mockReleaseGitHub) {
				m.setFile("main", manifestPath, "{}\n", "blob-1")
				m.branches["release/sample-prod"] = releaseTestOldPRSHA
				m.failUpdateRef = http.StatusInternalServerError
			},
		},
		{
			name: "list pulls 500",
			dir:  repoDir,
			configure: func(m *mockReleaseGitHub) {
				m.setFile("main", manifestPath, "{}\n", "blob-1")
				m.failListPRs = http.StatusInternalServerError
			},
		},
		{
			name: "create pull 500",
			dir:  repoDir,
			configure: func(m *mockReleaseGitHub) {
				m.setFile("main", manifestPath, "{}\n", "blob-1")
				m.failCreatePR = http.StatusInternalServerError
			},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				mock := newMockReleaseGitHub()
				tc.configure(mock)

				server := httptest.NewServer(mock)
				defer server.Close()

				service := newReleaseTestService(server.URL, nil)
				err := service.UpdateRelease(
					t.Context(),
					ReleaseUpdateRequest{
						Directory:        tc.dir,
						Repository:       releaseTestRepository,
						Branch:           "main",
						SourceRepository: releaseTestSourceRepo,
						Commit:           releaseTestCommitA,
						Digests:          map[string]string{"app_digest": testDigest("a")},
					},
				)
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			},
		)
	}

	t.Run(
		"missing github token on valid enrollment",
		func(t *testing.T) {
			service := NewService(Dependencies{
				Environment: func(string) string { return "" },
				HTTPClient:  http.DefaultClient,
			})
			err := service.UpdateRelease(
				t.Context(),
				ReleaseUpdateRequest{
					Directory:        directRepoDir,
					Repository:       releaseTestRepository,
					Branch:           "main",
					SourceRepository: releaseTestSourceRepo,
					Commit:           releaseTestCommitA,
					Digests:          map[string]string{"app_digest": testDigest("a")},
				},
			)
			if !errors.Is(err, errMissingGitHubToken) {
				t.Fatalf("got %v, want %v", err, errMissingGitHubToken)
			}
		},
	)
}
