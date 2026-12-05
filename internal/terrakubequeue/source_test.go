package terrakubequeue

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/file"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
)

const (
	queueTestRoot             = "opentofu/qa"
	queueTestTarget           = "qa"
	queueTestBranch           = promotionBranchPrefix + queueTestTarget
	queueTestRootHCL          = "opentofu/qa/main.tf"
	queueTestSharedHCL        = "opentofu/modules/shared/main.tf"
	queueTestExternalHCL      = "external/module/main.tf"
	queueTestServicesHCL      = "opentofu/qa/example-service.tf"
	queueTestUnrelatedHCL     = "opentofu/modules/unrelated/main.tf"
	queueTestSharedFile       = "opentofu/modules/shared/config"
	queueTestLocalFile        = "opentofu/qa/input"
	queueTestServiceFile      = "opentofu/modules/example-guest/files/example.service"
	queueTestTemplateFile     = "opentofu/modules/example-guest/files/example.conf.tftpl"
	queueTestExternalFile     = "external/module/config"
	queueTestPromotionRefSpec = "refs/heads/main:refs/heads/" + queueTestBranch
	queueTestMainRefSpec      = "refs/heads/main:refs/heads/main"
)

func TestGitPromotionClaimsReviewedCommitsInOrder(t *testing.T) {
	remote := t.TempDir()
	local := t.TempDir()
	remoteRepo, err := git.PlainInit(remote, true)
	if err != nil {
		t.Fatal(err)
	}

	localRepo, err := git.PlainInitWithOptions(
		local,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	worktree, err := localRepo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	// go-git serves the temporary repository inside the test process.
	client.InstallProtocol("file", server.DefaultServer)
	t.Cleanup(func() { client.InstallProtocol("file", file.DefaultClient) })

	origin, err := localRepo.CreateRemote(&config.RemoteConfig{
		Name: "origin",
		URLs: []string{remote},
	})
	if err != nil {
		t.Fatal(err)
	}

	push := func(spec config.RefSpec) {
		t.Helper()
		if err := origin.PushContext(
			t.Context(),
			&git.PushOptions{RefSpecs: []config.RefSpec{spec}},
		); err != nil {
			t.Fatal(err)
		}
	}

	src := gitSource{
		Directory:        local,
		Root:             queueTestRoot,
		Branch:           queueTestBranch,
		allowLocalRemote: true,
	}
	write := func(name, body string) {
		name = filepath.Join(local, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() string {
		t.Helper()
		if err := worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
			t.Fatal(err)
		}

		hash, err := worktree.Commit(
			"Update fixture",
			&git.CommitOptions{
				Author: &object.Signature{
					Name:  "Queue Test",
					Email: "queue@example.invalid",
					When:  time.Unix(0, 0),
				},
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		return hash.String()
	}
	write(queueTestRootHCL, `module "shared" { source = "../modules/shared" }`)
	write(queueTestSharedHCL, `module "external" { source = "../../../external/module" }`)
	write(queueTestExternalHCL, "")
	write(
		queueTestServicesHCL,
		`locals {
 service = file("${path.module}/../modules/example-guest/files/example.service")
 config = templatefile("${path.module}/../modules/example-guest/files/example.conf.tftpl", {})
}`,
	)
	enrollment := `{"version":1,"apps":[{"name":"first","repository":"org/first","deployments":[{"name":"qa","root":"opentofu/qa","promotion_branch":"terrakube/qa","environment":"qa","enabled":false,"shared_inputs":["external/shared"]}]}]}`
	write(registryPath, enrollment)
	base := commit()
	push(queueTestPromotionRefSpec)
	write(queueTestUnrelatedHCL, "")
	unrelated := commit()
	write(queueTestSharedFile, "first")
	first := commit()
	write(queueTestLocalFile, "second")
	second := commit()
	write(queueTestServiceFile, "service")
	service := commit()
	write(queueTestTemplateFile, "config")
	config := commit()
	if _, err := worktree.Remove(queueTestServiceFile); err != nil {
		t.Fatal(err)
	}

	removed := commit()
	write(queueTestExternalFile, "new")
	external := commit()
	write(registryPath, enrollment+"\n")
	enrollmentChange := commit()
	push(queueTestMainRefSpec)
	write(registryPath, "this unreviewed worktree content must not become deployment input")
	entries, err := readTargets(t.Context(), local)
	if err != nil || len(entries) != 1 || entries[0].Name != "qa" || *entries[0].Enabled {
		t.Fatalf("expected disabled target from reviewed main: %v", err)
	}

	if err := NewService(Dependencies{}).Deploy(
		t.Context(),
		"qa",
		local,
	); !errors.Is(err, errDisabled) {
		t.Fatal("disabled target should fail before authorization", err)
	}

	for _, pair := range [][2]string{
		{base, unrelated},
		{unrelated, first},
		{first, second},
		{second, service},
		{service, config},
		{config, removed},
		{removed, external},
		{external, enrollmentChange},
	} {
		next, err := src.NextCommit(t.Context(), pair[0])
		if err != nil || next != pair[1] {
			t.Fatalf("next %s: %v", next, err)
		}

		if err := src.Promote(t.Context(), pair[0], next); err != nil {
			t.Fatal(err)
		}

		if err := src.Promote(t.Context(), pair[0], next); err == nil {
			t.Fatal("a duplicate promotion won the claim")
		}

		if pair[0] == base {
			if err := src.Promote(t.Context(), base, second); err == nil {
				t.Fatal("a stale promotion skipped the current commit")
			}
		}

		ref, err := remoteRepo.Reference(plumbing.NewBranchReferenceName(src.Branch), true)
		if err != nil || ref.Hash().String() != next {
			t.Fatalf("remote promotion ref = %v, want %s (%v)", ref, next, err)
		}
	}

	if next, err := src.NextCommit(t.Context(), enrollmentChange); err != nil || next != "" {
		t.Fatalf("caught up %q: %v", next, err)
	}

	settings, err := localRepo.Config()
	if err != nil {
		t.Fatal(err)
	}

	settings.Remotes[git.DefaultRemoteName].URLs = []string{differentTestOrigin}
	if err := localRepo.SetConfig(settings); err != nil {
		t.Fatal(err)
	}

	src.expectedOrigin = expectedTestOrigin
	if err := src.Promote(t.Context(), base, first); !errors.Is(err, errPromotionOrigin) {
		t.Fatalf("expected incompatible Git origin to fail before authentication: %v", err)
	}

	settings.Raw.Section("extensions").SetOption("worktreeConfig", "true")
	if err := localRepo.SetConfig(settings); err != nil {
		t.Fatal(err)
	}

	entries, err = readTargets(t.Context(), local)
	if err != nil || len(entries) != 1 || entries[0].Name != "qa" {
		t.Fatalf("expected reviewed enrollment from worktree-config repository: %v", err)
	}
}
