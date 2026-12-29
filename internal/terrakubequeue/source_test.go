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
	queueTestBranch           = "terrakube/tack-qa"
	queueTestRootHCL          = "opentofu/qa/main.tf"
	queueTestSharedHCL        = "opentofu/modules/shared/main.tf"
	queueTestExternalHCL      = "external/module/main.tf"
	queueTestServicesHCL      = "opentofu/qa/ndppd.tf"
	queueTestUnrelatedHCL     = "opentofu/modules/unrelated/main.tf"
	queueTestSharedFile       = "opentofu/modules/shared/config.tf"
	queueTestLocalFile        = "opentofu/qa/input.tf"
	queueTestServiceFile      = "opentofu/modules/docker-guest/files/ndppd.service"
	queueTestTemplateFile     = "opentofu/modules/docker-guest/files/ndppd.conf.tftpl"
	queueTestExternalFile     = "external/module/config.tf"
	queueTestPromotionRefSpec = "refs/heads/main:refs/heads/terrakube/tack-qa"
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
 service = file("${path.module}/../modules/docker-guest/files/ndppd.service")
 config = templatefile("${path.module}/../modules/docker-guest/files/ndppd.conf.tftpl", {})
}`,
	)
	write(
		registryPath,
		`{"version":1,"apps":[{"name":"first","repository":"org/first","deployments":[{"name":"qa","root":"opentofu/qa","promotion_branch":"terrakube/qa","environment":"qa","enabled":false,"shared_inputs":["external/shared"],"depends_on":[]}]}]}`,
	)
	base := commit()
	push(queueTestPromotionRefSpec)
	write(queueTestUnrelatedHCL, "")
	commit()
	write(queueTestSharedFile, "# first\n")
	first := commit()
	write(queueTestLocalFile, "# second\n")
	second := commit()
	write(queueTestServiceFile, "service")
	service := commit()
	write(queueTestTemplateFile, "config")
	config := commit()
	if _, err := worktree.Remove(queueTestServiceFile); err != nil {
		t.Fatal(err)
	}

	removed := commit()
	write(queueTestExternalFile, "# new\n")
	external := commit()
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
		{base, first},
		{first, second},
		{second, service},
		{service, config},
		{config, removed},
		{removed, external},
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

	if next, err := src.NextCommit(t.Context(), external); err != nil || next != "" {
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

func TestAffectedFilesetGlobMatching(t *testing.T) {
	const (
		workspaceRoot   = "opentofu/shared/cloudflare-tokens"
		tokenFile       = "opentofu/onepassword/connect/cloudflare-token.json"
		deepTokenFile   = "opentofu/a/b/c/cloudflare-token.json"
		topTokenFile    = "opentofu/cloudflare-token.json"
		unrelatedTFFile = "opentofu/onepassword/connect/tunnel.tf"
	)

	scenarios := []struct {
		name            string
		initialFiles    map[string]string
		expectUnrelated bool
	}{
		{
			name: "direct fileset matches token files only",
			initialFiles: map[string]string{
				workspaceRoot + "/main.tf": `locals {
  token_files = fileset("${path.module}/../..", "*/**/cloudflare-token.json")
}`,
			},
			expectUnrelated: false,
		},
		{
			name: "cross-file locals with format root matches token files only",
			initialFiles: map[string]string{
				workspaceRoot + "/tokens.tf": `locals {
  service_token_root_rel = "../.."
  service_token_glob     = "*/**/cloudflare-token.json"
  path_format            = "%s/%s"
}`,
				workspaceRoot + "/wiring.tf": `locals {
  service_token_root  = format(local.path_format, path.module, local.service_token_root_rel)
  service_token_files = fileset(local.service_token_root, local.service_token_glob)
  service_tokens = {
    for rel_path in local.service_token_files :
    rel_path => jsondecode(file(format(local.path_format, local.service_token_root, rel_path)))
  }
}`,
			},
			expectUnrelated: false,
		},
		{
			name: "cross-file locals with template root matches token files only",
			initialFiles: map[string]string{
				workspaceRoot + "/tokens.tf": `locals {
  service_token_root = "${path.module}/../.."
  service_token_glob = "*/**/cloudflare-token.json"
  path_format        = "%s/%s"
}`,
				workspaceRoot + "/wiring.tf": `locals {
  service_token_files = fileset(local.service_token_root, local.service_token_glob)
  service_tokens = {
    for rel_path in local.service_token_files :
    rel_path => jsondecode(file(format(local.path_format, local.service_token_root, rel_path)))
  }
}`,
			},
			expectUnrelated: false,
		},
		{
			name: "dynamic fileset pattern falls back to base directory prefix",
			initialFiles: map[string]string{
				workspaceRoot + "/tokens.tf": `locals {
  service_token_root = "${path.module}/../.."
}`,
				workspaceRoot + "/wiring.tf": `locals {
  service_token_files = fileset(local.service_token_root, var.token_glob)
}`,
			},
			expectUnrelated: true,
		},
	}

	for _, scenario := range scenarios {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				local := t.TempDir()
				repo, err := git.PlainInitWithOptions(
					local,
					&git.PlainInitOptions{
						InitOptions: git.InitOptions{
							DefaultBranch: plumbing.NewBranchReferenceName("main"),
						},
					},
				)
				if err != nil {
					t.Fatal(err)
				}

				worktree, err := repo.Worktree()
				if err != nil {
					t.Fatal(err)
				}

				write := func(rel, body string) {
					t.Helper()
					full := filepath.Join(local, rel)
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatal(err)
					}

					if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}

				commit := func() string {
					t.Helper()
					if err := worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
						t.Fatal(err)
					}

					hash, err := worktree.Commit(
						"Update fileset fixture",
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

				for rel, body := range scenario.initialFiles {
					write(rel, body)
				}

				base := commit()
				src := gitSource{
					Directory:        local,
					Root:             workspaceRoot,
					Branch:           queueTestBranch,
					allowLocalRemote: true,
				}

				write(unrelatedTFFile, `resource "null_resource" "unrelated" {}`)
				unrelatedCommit := commit()
				gotUnrelated, err := src.affected(t.Context(), base, unrelatedCommit)
				if err != nil {
					t.Fatal(err)
				}

				if gotUnrelated != scenario.expectUnrelated {
					t.Fatalf(
						"unrelated .tf affected = %v, want %v",
						gotUnrelated,
						scenario.expectUnrelated,
					)
				}

				write(topTokenFile, `{}`)
				topCommit := commit()
				gotTop, err := src.affected(t.Context(), unrelatedCommit, topCommit)
				if err != nil {
					t.Fatal(err)
				}

				if gotTop != scenario.expectUnrelated {
					t.Fatalf(
						"top-level token file affected = %v, want %v",
						gotTop,
						scenario.expectUnrelated,
					)
				}

				write(tokenFile, `{"service":"connect"}`)
				addedCommit := commit()
				gotAdded, err := src.affected(t.Context(), topCommit, addedCommit)
				if err != nil || !gotAdded {
					t.Fatalf("added token file affected = %v, err = %v; want true", gotAdded, err)
				}

				write(tokenFile, `{"service":"connect","version":2}`)
				modifiedCommit := commit()
				gotModified, err := src.affected(t.Context(), addedCommit, modifiedCommit)
				if err != nil || !gotModified {
					t.Fatalf(
						"modified token file affected = %v, err = %v; want true",
						gotModified,
						err,
					)
				}

				if _, err := worktree.Remove(tokenFile); err != nil {
					t.Fatal(err)
				}

				deletedCommit := commit()
				gotDeleted, err := src.affected(t.Context(), modifiedCommit, deletedCommit)
				if err != nil || !gotDeleted {
					t.Fatalf(
						"deleted token file affected = %v, err = %v; want true",
						gotDeleted,
						err,
					)
				}

				write(deepTokenFile, `{"service":"deep"}`)
				deepCommit := commit()
				gotDeep, err := src.affected(t.Context(), deletedCommit, deepCommit)
				if err != nil || !gotDeep {
					t.Fatalf(
						"deep nested token file affected = %v, err = %v; want true",
						gotDeep,
						err,
					)
				}
			},
		)
	}
}

func TestAffectedNonOpenTofuFiles(t *testing.T) {
	local := t.TempDir()
	repo, err := git.PlainInitWithOptions(
		local,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{
				DefaultBranch: plumbing.NewBranchReferenceName("main"),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(local, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	commit := func() string {
		t.Helper()
		if err := worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
			t.Fatal(err)
		}

		hash, err := worktree.Commit(
			"Update non-opentofu fixture",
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

	write(
		"opentofu/app/main.tf",
		`locals {
  unit_format = "%s/files/%s"
  static_file = file("${path.module}/files/static.conf")
}
resource "null_resource" "unit" {
  triggers = {
    body   = file(format(local.unit_format, path.module, each.value))
    script = "${path.module}/scripts/refresh.sh"
  }
}`,
	)
	write(
		"opentofu/secrets/main.tf",
		`locals {
  access_files = fileset("${path.module}/..", "*/**/secrets-access.yaml")
}`,
	)
	base := commit()

	appSource := gitSource{Directory: local, Root: "opentofu/app", allowLocalRemote: true}
	secretsSource := gitSource{Directory: local, Root: "opentofu/secrets", allowLocalRemote: true}

	steps := []struct {
		name        string
		path        string
		body        string
		wantApp     bool
		wantSecrets bool
	}{
		{
			name:        "colocated manifest selects reader only",
			path:        "opentofu/app/secrets-access.yaml",
			body:        "paths: [app]\n",
			wantApp:     false,
			wantSecrets: true,
		},
		{
			name:        "unreferenced sibling manifest selects neither",
			path:        "opentofu/app/seaweedfs-collingwood.yaml",
			body:        "bucket: app\n",
			wantApp:     false,
			wantSecrets: false,
		},
		{
			name:        "referenced file under files directory selects app",
			path:        "opentofu/app/files/storage.mount",
			body:        "[Unit]\n",
			wantApp:     true,
			wantSecrets: false,
		},
		{
			name:        "script attribute path selects app",
			path:        "opentofu/app/scripts/refresh.sh",
			body:        "#!/bin/sh\n",
			wantApp:     true,
			wantSecrets: false,
		},
		{
			name:        "tfvars file in root selects app",
			path:        "opentofu/app/prod.auto.tfvars",
			body:        "replicas = 4\n",
			wantApp:     true,
			wantSecrets: false,
		},
		{
			name:        "nested child tf file does not select parent",
			path:        "opentofu/app/nested/main.tf",
			body:        "locals {}\n",
			wantApp:     false,
			wantSecrets: false,
		},
	}

	prev := base

	for _, step := range steps {
		write(step.path, step.body)
		next := commit()

		gotApp, err := appSource.affected(t.Context(), prev, next)
		if err != nil {
			t.Fatalf("%s app: %v", step.name, err)
		}

		if gotApp != step.wantApp {
			t.Fatalf("%s app affected = %v, want %v", step.name, gotApp, step.wantApp)
		}

		gotSecrets, err := secretsSource.affected(t.Context(), prev, next)
		if err != nil {
			t.Fatalf("%s secrets: %v", step.name, err)
		}

		if gotSecrets != step.wantSecrets {
			t.Fatalf("%s secrets affected = %v, want %v", step.name, gotSecrets, step.wantSecrets)
		}

		prev = next
	}
}
