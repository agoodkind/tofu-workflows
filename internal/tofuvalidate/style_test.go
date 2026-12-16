package tofuvalidate

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func TestCheckStyleFullScan(t *testing.T) {
	t.Run(
		"accepts compliant root workspace and module files",
		func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(
				t,
				filepath.Join(root, "app", "wiring.tf"),
				`# This file wires application modules for staging deployments.

module "app" {
  source  = "../modules/app"
  version = "1.0.0"

  name      = local.app_name
  empty_str = ""
}

locals {
  app_name = var.name
  filtered = {
    for item in var.items :
    item.key => item
    if item != null
  }
}

output "app_name" {
  value = local.app_name
}
`,
			)
			writeTestFile(
				t,
				filepath.Join(root, "app", "imports.tf"),
				`# This file declares one-time import targets for staging resources.

import {
  to = null_resource.items["alpha"]
  id = "alpha"
}
`,
			)
			writeTestFile(
				t,
				filepath.Join(root, "app", "moved.tf"),
				`# This file declares state moves for staging resources.

moved {
  from = null_resource.old[0]
  to   = null_resource.items["alpha"]
}
`,
			)
			writeTestFile(
				t,
				filepath.Join(root, "app", "removed.tf"),
				`# This file declares state removals for staging resources.

removed {
  from = null_resource.legacy[0]
  lifecycle {
    destroy = false
  }
}
`,
			)
			writeTestFile(
				t,
				filepath.Join(root, "modules", "app", "main.tf"),
				`# This file defines application resources for staging and production.

locals {
  dynamic_lookup = var.items[var.key]
  hyphen_lookup  = var.items["with-hyphen"]
}
`,
			)
			writeTestFile(
				t,
				filepath.Join(root, "modules", "app", "wiring.tf"),
				`# This file wires derived maps for reusable application modules.

locals {
  mapped = merge(
    { for k, v in var.items : k => v },
    var.extra,
  )
}
`,
			)

			var out bytes.Buffer
			err := CheckStyle(
				t.Context(),
				StyleOptions{
					Directory: root,
					Stdout:    &out,
				},
			)
			if err != nil {
				t.Fatalf("unexpected error: %v\noutput:\n%s", err, out.String())
			}

			if out.Len() != 0 {
				t.Fatalf("expected no output, got:\n%s", out.String())
			}
		},
	)

	t.Run(
		"rejects test files and header comment violations",
		func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, "app", "suite.tftest.hcl"), `run "ok" {}`)
			writeTestFile(t, filepath.Join(root, "app", "other.tofutest.hcl"), `run "ok" {}`)
			writeTestFile(t, filepath.Join(root, "app", "no_header.tf"), "locals {}\n")
			writeTestFile(
				t,
				filepath.Join(root, "app", "definite_article.tf"),
				"# This file defines the application network.\nlocals {}\n",
			)
			writeTestFile(
				t,
				filepath.Join(root, "app", "capital_article.tf"),
				"# The file defines an application network.\nlocals {}\n",
			)

			var out bytes.Buffer
			err := CheckStyle(
				t.Context(),
				StyleOptions{
					Directory: root,
					Stdout:    &out,
				},
			)
			if !errors.Is(err, errStyleViolations) {
				t.Fatalf("got error %v, want %v", err, errStyleViolations)
			}

			got := out.String()

			for _, want := range []string{
				"app/suite.tftest.hcl:1:1: omit OpenTofu test files",
				"app/other.tofutest.hcl:1:1: omit OpenTofu test files",
				"app/no_header.tf:1:1: start file with a single-sentence header comment",
				"app/definite_article.tf:1:1: omit definite articles",
				"app/capital_article.tf:1:1: omit definite articles",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("output missing %q:\n%s", want, got)
				}
			}
		},
	)

	t.Run(
		"rejects disallowed blocks, prevent_destroy, placement, and ternaries",
		func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(
				t,
				filepath.Join(root, "app", "main.tf"),
				`# This file defines application resources for staging.

module "bad_place" {
  source = "../modules/app"
}

import {
  to = null_resource.a
  id = "a"
}

moved {
  from = null_resource.a
  to   = null_resource.b
}

removed {
  from = null_resource.b
  lifecycle {
    destroy = false
  }
}

check "health" {
  assert {
    condition     = true
    error_message = "bad"
  }
}

variable "name" {
  type = string
  validation {
    condition     = true
    error_message = "bad"
  }
}

resource "null_resource" "a" {
  triggers = {
    mode = var.enabled ? "on" : "off"
  }

  lifecycle {
    prevent_destroy = true
    precondition {
      condition     = true
      error_message = "bad"
    }
    postcondition {
      condition     = true
      error_message = "bad"
    }
  }
}
`,
			)

			var out bytes.Buffer
			err := CheckStyle(
				t.Context(),
				StyleOptions{
					Directory: root,
					Stdout:    &out,
				},
			)
			if !errors.Is(err, errStyleViolations) {
				t.Fatalf("got error %v, want %v", err, errStyleViolations)
			}

			got := out.String()

			for _, want := range []string{
				"define module blocks in wiring.tf",
				"define import blocks in imports.tf",
				"define moved blocks in moved.tf",
				"define removed blocks in removed.tf",
				"omit check blocks",
				"omit assert blocks",
				"omit validation blocks",
				"omit ternary conditional expressions",
				"omit lifecycle prevent_destroy",
				"omit precondition blocks",
				"omit postcondition blocks",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("output missing %q:\n%s", want, got)
				}
			}
		},
	)

	t.Run(
		"enforces wiring.tf block and literal rules",
		func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(
				t,
				filepath.Join(root, "app", "wiring.tf"),
				`# This file wires application modules for staging.

resource "null_resource" "forbidden" {}

module "app" {
  source  = "../modules/app"
  version = "1.0.0"

  literal_str  = "nope"
  literal_num  = 42
  literal_bool = true
  literal_null = null
  empty_ok     = ""
  null_cmp_ok  = var.x == null
}

locals {
  bad_local = "literal"
}

output "bad_out" {
  value = 123
}
`,
			)

			var out bytes.Buffer
			err := CheckStyle(
				t.Context(),
				StyleOptions{
					Directory: root,
					Stdout:    &out,
				},
			)
			if !errors.Is(err, errStyleViolations) {
				t.Fatalf("got error %v, want %v", err, errStyleViolations)
			}

			got := out.String()
			if !strings.Contains(got, "wiring.tf allows only module, locals, and output blocks") {
				t.Errorf("missing wiring block violation:\n%s", got)
			}

			// Expect 6 literal violations: literal_str, literal_num, literal_bool, literal_null, bad_local, bad_out.
			// source, version, empty_ok, and null_cmp_ok must not be flagged.
			literalCount := strings.Count(got, "omit literal values in wiring.tf")
			if literalCount != 6 {
				t.Errorf("got %d literal violations, want 6:\n%s", literalCount, got)
			}
		},
	)

	t.Run(
		"enforces index subscript, inline for, merge, and state transition resource rules",
		func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(
				t,
				filepath.Join(root, "app", "main.tf"),
				`# This file defines application resources for staging.

locals {
  root_index = var.items[var.key]
  root_for   = [for item in var.items : item]
  root_merge = merge(var.a, var.b)
}
`,
			)
			writeTestFile(
				t,
				filepath.Join(root, "app", "imports.tf"),
				`# This file declares one-time import targets for staging resources.

data "null_data_source" "ok" {}
locals {
  ok_for   = [for item in var.items : item]
  ok_merge = merge(var.a, var.b)
}
output "ok" {
  value = local.ok_merge
}
resource "null_resource" "forbidden" {}
`,
			)
			writeTestFile(
				t,
				filepath.Join(root, "modules", "app", "main.tf"),
				`# This file defines reusable application resources.

locals {
  num_trav  = var.items[0]
  str_trav  = var.items["alpha_1"]
  rel_num   = values(var.items)[1]
  rel_str   = values(var.items)["beta"]
  dyn_ok    = var.items[var.key]
  hyphen_ok = var.items["with-hyphen"]
  for_bad   = [for item in var.items : item]
  merge_bad = merge(var.a, var.b)
}
`,
			)

			var out bytes.Buffer
			err := CheckStyle(
				t.Context(),
				StyleOptions{
					Directory: root,
					Stdout:    &out,
				},
			)
			if !errors.Is(err, errStyleViolations) {
				t.Fatalf("got error %v, want %v", err, errStyleViolations)
			}

			got := out.String()

			for _, want := range []string{
				"app/main.tf:4:",
				"omit index subscripts in root workspace files",
				"app/main.tf:5:",
				"omit inline for expressions outside wiring.tf",
				"app/main.tf:6:",
				"omit merge calls outside wiring.tf",
				"app/imports.tf:11:",
				"omit resource blocks in state transition files",
				"modules/app/main.tf:4:",
				"omit numeric literal index subscripts",
				"modules/app/main.tf:5:",
				"use attribute access instead of string literal index subscripts",
				"modules/app/main.tf:6:",
				"modules/app/main.tf:7:",
				"modules/app/main.tf:10:",
				"modules/app/main.tf:11:",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("output missing %q:\n%s", want, got)
				}
			}

			for _, unwanted := range []string{
				"app/imports.tf:3:",
				"app/imports.tf:5:",
				"app/imports.tf:6:",
				"app/imports.tf:8:",
				"modules/app/main.tf:8:",
				"modules/app/main.tf:9:",
			} {
				if strings.Contains(got, unwanted) {
					t.Errorf("unexpected violation on %q:\n%s", unwanted, got)
				}
			}
		},
	)
}

func TestCheckStyleGitDiffScope(t *testing.T) {
	repoDir := t.TempDir()
	repo, wt := initTestGitRepo(t, repoDir)

	// Commit legacy violations on main that must be ignored when untouched.
	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "legacy.tf"),
		`# This file defines the legacy configuration.

locals {
  legacy_ternary = var.a ? "x" : "y"
  keep_me        = var.b
}
`,
	)
	commitAll(t, wt, "Add legacy baseline")
	checkoutNewBranch(t, repo, wt, "feature")

	// Modify only a clean line in legacy.tf and add a compliant new file.
	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "legacy.tf"),
		`# This file defines the legacy configuration.

locals {
  legacy_ternary = var.a ? "x" : "y"
  keep_me        = var.c
}
`,
	)
	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "clean.tf"),
		`# This file defines clean staging locals.

locals {
  value = var.c
}
`,
	)
	commitAll(t, wt, "Edit clean line and add clean file")

	var out bytes.Buffer
	err := CheckStyle(
		t.Context(),
		StyleOptions{
			Directory: filepath.Join(repoDir, "opentofu"),
			BaseRef:   "main",
			Stdout:    &out,
		},
	)
	if err != nil {
		t.Fatalf("expected clean diff to pass, got %v\noutput:\n%s", err, out.String())
	}

	// Now add a violation in a newly added file and modify line 1 of legacy.tf.
	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "legacy.tf"),
		`# This file still defines the legacy configuration.

locals {
  legacy_ternary = var.a ? "x" : "y"
  keep_me        = var.c
}
`,
	)
	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "bad_new.tf"),
		`# This file defines new resources for staging.

locals {
  bad = var.a ? "x" : "y"
}
`,
	)
	commitAll(t, wt, "Introduce violations in diff")

	out.Reset()
	err = CheckStyle(
		t.Context(),
		StyleOptions{
			Directory: filepath.Join(repoDir, "opentofu"),
			BaseRef:   "main",
			Stdout:    &out,
		},
	)
	if !errors.Is(err, errStyleViolations) {
		t.Fatalf("got error %v, want %v", err, errStyleViolations)
	}

	got := out.String()
	if !strings.Contains(got, "app/legacy.tf:1:1: omit definite articles") {
		t.Errorf("expected header violation on modified line 1:\n%s", got)
	}

	if strings.Contains(got, "app/legacy.tf:4:") {
		t.Errorf("did not expect violation on untouched legacy line 4:\n%s", got)
	}

	if !strings.Contains(got, "app/bad_new.tf:4:") {
		t.Errorf("expected violation in newly added file:\n%s", got)
	}
}

func TestRunChecksStyleBeforeValidation(t *testing.T) {
	repoDir := t.TempDir()
	repo, wt := initTestGitRepo(t, repoDir)

	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "providers.tf"),
		"# This file configures providers for staging.\nprovider \"opadmin\" {}\n",
	)
	commitAll(t, wt, "Add baseline")
	checkoutNewBranch(t, repo, wt, "feature")

	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "bad.tf"),
		"# This file defines staging locals.\nlocals {\n  x = var.a ? 1 : 2\n}\n",
	)
	commitAll(t, wt, "Add violation")

	t.Setenv(githubWorkspaceEnv, "")

	var stdout bytes.Buffer
	err := Run(
		t.Context(),
		Options{
			Directory:    filepath.Join(repoDir, "opentofu"),
			Style:        true,
			StyleBaseRef: "main",
			TofuBinary:   "nonexistent-tofu-binary",
			Stdout:       &stdout,
		},
	)
	if !errors.Is(err, errStyleViolations) {
		t.Fatalf("got error %v, want %v", err, errStyleViolations)
	}

	if !strings.Contains(stdout.String(), "app/bad.tf:3:") {
		t.Fatalf("expected style violation output, got:\n%s", stdout.String())
	}
}

func TestCheckStyleMissingBaseRef(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	_, wt := initTestGitRepo(t, repoDir)
	writeTestFile(
		t,
		filepath.Join(repoDir, "opentofu", "app", "main.tf"),
		"# This file defines app resources for style base-ref tests.\n\nlocals {\n  name = \"app\"\n}\n",
	)
	commitAll(t, wt, "initial")

	var out bytes.Buffer
	err := CheckStyle(
		t.Context(),
		StyleOptions{
			Directory: filepath.Join(repoDir, "opentofu"),
			BaseRef:   "origin/main",
			Stdout:    &out,
		},
	)
	if !errors.Is(err, errMissingBaseRef) {
		t.Fatalf("got error %v, want %v", err, errMissingBaseRef)
	}

	if !strings.Contains(err.Error(), "fetch-depth: 0") {
		t.Fatalf("expected fetch-depth guidance in error, got: %v", err)
	}
}

func initTestGitRepo(t *testing.T, dir string) (*git.Repository, *git.Worktree) {
	t.Helper()

	repo, err := git.PlainInitWithOptions(
		dir,
		&git.PlainInitOptions{
			InitOptions: git.InitOptions{
				DefaultBranch: plumbing.NewBranchReferenceName("main"),
			},
			Bare: false,
		},
	)
	if err != nil {
		t.Fatalf("init git repo: %v", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("open git worktree: %v", err)
	}

	return repo, wt
}

func commitAll(t *testing.T, wt *git.Worktree, msg string) {
	t.Helper()

	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatalf("git add: %v", err)
	}

	_, err := wt.Commit(
		msg,
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Style Test",
				Email: "style@example.invalid",
				When:  time.Unix(0, 0),
			},
		},
	)
	if err != nil {
		t.Fatalf("git commit: %v", err)
	}
}

func checkoutNewBranch(t *testing.T, repo *git.Repository, wt *git.Worktree, name string) {
	t.Helper()

	head, err := repo.Head()
	if err != nil {
		t.Fatalf("read git HEAD: %v", err)
	}

	err = wt.Checkout(&git.CheckoutOptions{
		Hash:   head.Hash(),
		Branch: plumbing.NewBranchReferenceName(name),
		Create: true,
	})
	if err != nil {
		t.Fatalf("checkout branch %s: %v", name, err)
	}
}
