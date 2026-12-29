package terrakubequeue

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func (fixture submitFixture) pushChanges(t *testing.T, files map[string]string) string {
	t.Helper()

	for name, body := range files {
		path := filepath.Join(fixture.local, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := fixture.worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}

	hash, err := fixture.worktree.Commit(
		"Update deployments",
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Queue",
				Email: "queue@example.invalid",
				When:  time.Unix(1, 0),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := fixture.origin.PushContext(
		t.Context(),
		&git.PushOptions{
			RefSpecs: []config.RefSpec{submitTestMainRef},
		},
	); err != nil {
		t.Fatal(err)
	}

	return hash.String()
}

func TestSubmitEnrollmentHistory(t *testing.T) {
	fixture := createSubmitFixture(t)
	// Commit the directory before enrolling it. Older commits lack this directory.
	const root = "opentofu/gamma/main.tf"
	const gamma = "44444444-4444-4444-8444-444444444444"
	fixture.pushChanges(t, map[string]string{root: "locals { version = 1 }"})

	catalog := `{"version":1,"apps":[{"name":"configs","repository":"example/configuration","deployments":[
		{"name":"alpha","root":"opentofu/alpha","workspace_id":"` + submitTestAlphaWSID + `","enabled":true,"shared_inputs":[],"depends_on":[]},
		{"name":"gamma","root":"opentofu/gamma","workspace_id":"` + gamma + `","enabled":true,"shared_inputs":[],"depends_on":[]},
		{"name":"disabled","root":"opentofu/disabled","workspace_id":"` + submitTestDisabledWSID + `","enabled":true,"shared_inputs":[],"depends_on":[]}
	]}]}`
	enabled := fixture.pushChanges(t, map[string]string{registryPath: catalog})
	fake := &fakeTerrakubeServer{existing: map[string]string{}}
	service := newTestSubmitService(fake)

	for range 2 {
		if err := service.Submit(t.Context(), fixture.local, fixture.base, enabled); err != nil {
			t.Fatal(err)
		}
	}

	// Current policy has retired beta. The edit to disabled predates activation.
	want := []struct{ workspace, commit string }{
		{submitTestAlphaWSID, fixture.sharedEdit},
		{submitTestAlphaWSID, fixture.alphaEdit},
		{gamma, enabled},
		{submitTestDisabledWSID, enabled},
	}
	if len(fake.submitted) != len(want) {
		t.Fatalf("unexpected jobs: %+v", fake.submitted)
	}

	for i, job := range fake.submitted {
		if job.workspaceID != want[i].workspace || job.commitID != want[i].commit {
			t.Fatalf("unexpected job %d: %+v", i, job)
		}
	}
}
