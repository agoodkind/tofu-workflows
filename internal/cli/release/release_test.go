package release

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/cli"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func TestNewCmdHelpListsUpdate(t *testing.T) {
	var out bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := NewCmd(factory)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute release --help: %v", err)
	}

	if !strings.Contains(out.String(), "update") {
		t.Fatalf("expected update in help output, got:\n%s", out.String())
	}
}

func TestUpdateRejectsPositionalArgs(t *testing.T) {
	var out bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := NewCmd(factory)
	cmd.SetArgs([]string{"update", "unexpected"})

	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
}

func TestUpdateRejectsInvalidDigestsJSON(t *testing.T) {
	var out bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := NewCmd(factory)
	cmd.SetArgs([]string{"update", "--digests", "not-json"})

	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("expected error for invalid digests JSON")
	}
}

func TestUpdateReadsEnvironmentAndCallsGitHubAPI(t *testing.T) {
	repoDir := t.TempDir()
	repo, err := git.PlainInitWithOptions(
		repoDir,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{
				DefaultBranch: plumbing.NewBranchReferenceName("main"),
			},
		},
	)
	if err != nil {
		t.Fatalf("init repo: %v", err)
	}

	enrollments := `{"version":1,"apps":[{"name":"svc","repository":"org/svc","deployments":[` +
		`{"name":"svc-qa","root":"opentofu/svc/qa","workspace_id":"11111111-1111-4000-8000-111111111111",` +
		`"enabled":true,"shared_inputs":[],"depends_on":[],"release_manifest":"opentofu/svc/qa/release.json","release_mode":"direct"}]}]}`

	for relPath, content := range map[string]string{
		".github/terrakube/enrollments.json": enrollments,
		"opentofu/svc/qa/main.tf":            "terraform {}\n",
	} {
		full := filepath.Join(repoDir, relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", relPath, err)
		}

		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", relPath, err)
		}
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}

	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatalf("add: %v", err)
	}

	hash, err := wt.Commit(
		"Init",
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "CLI Test",
				Email: "cli@example.invalid",
				When:  time.Unix(0, 0),
			},
		},
	)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}

	if err := repo.Storer.SetReference(
		plumbing.NewHashReference(plumbing.NewRemoteReferenceName("origin", "main"), hash),
	); err != nil {
		t.Fatalf("set origin/main: %v", err)
	}

	updated := false
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/repos/org/configs/contents/opentofu/svc/qa/release.json":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type":     "file",
					"encoding": "base64",
					"sha":      "blob-1",
					"content":  base64.StdEncoding.EncodeToString([]byte("{}\n")),
				})
			case r.Method == http.MethodPut && r.URL.Path == "/repos/org/configs/contents/opentofu/svc/qa/release.json":
				updated = true
				_ = json.NewEncoder(w).Encode(map[string]any{
					"content": map[string]any{"sha": "blob-2"},
					"commit":  map[string]any{"sha": "commit-2"},
				})
			default:
				http.NotFound(w, r)
			}
		}),
	)
	defer server.Close()

	digest := "sha256:" + strings.Repeat("a", 64)
	t.Setenv("GITHUB_TOKEN", "ghs_cli_test")
	t.Setenv("GITHUB_API_URL", server.URL)
	t.Setenv("GITHUB_WORKSPACE", repoDir)
	t.Setenv(githubRepositoryEnv, "org/configs")
	t.Setenv(releaseSourceRepoEnv, "org/svc")
	t.Setenv(releaseCommitEnv, "0123456789abcdef0123456789abcdef01234567")
	t.Setenv(releaseDigestsEnv, `{"app_digest":"`+digest+`"}`)
	t.Setenv(releaseBranchEnv, "main")
	t.Setenv(releaseDirectoryEnv, ".")

	var out bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := NewCmd(factory)
	cmd.SetArgs([]string{"update"})

	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute release update: %v", err)
	}

	if !updated {
		t.Fatal("expected GitHub Contents PUT request to update manifest")
	}
}
