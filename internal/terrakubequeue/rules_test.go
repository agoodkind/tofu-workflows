package terrakubequeue

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func TestRegistryValidatesDependencyRulesSchema(t *testing.T) {
	enabled := true
	alphaID := "11111111-1111-4000-8000-111111111111"
	betaID := "22222222-2222-4000-8000-222222222222"

	makeCatalog := func(rules []dependencyRule) registry {
		return registry{
			Version:         1,
			DependencyRules: rules,
			Apps: []application{
				{
					Name:       "configs",
					Repository: "org/configs",
					Deployments: []Target{
						{
							Name:        "alpha",
							Root:        "opentofu/alpha",
							WorkspaceID: alphaID,
							Enabled:     &enabled,
							Shared:      []string{},
							DependsOn:   []string{},
						},
						{
							Name:        "beta",
							Root:        "opentofu/beta",
							WorkspaceID: betaID,
							Enabled:     &enabled,
							Shared:      []string{},
							DependsOn:   []string{"alpha"},
						},
					},
				},
			},
		}
	}

	t.Run(
		"accepts valid rules of every type",
		func(t *testing.T) {
			catalog := makeCatalog([]dependencyRule{
				{
					Type:                dependencyRuleFile,
					File:                "secrets-access.yaml",
					Requires:            []string{"alpha"},
					ExcludeWorkspaces:   []string{"alpha"},
					ExcludeRootPrefixes: []string{"opentofu/proxmox/access/"},
				},
				{
					Type:        dependencyRuleFileGlob,
					Glob:        "seaweedfs-*.yaml",
					StripSuffix: ".yaml",
				},
				{
					Type:              dependencyRuleJSONFieldWorkspace,
					File:              "k8s-tenant.json",
					Field:             "cluster",
					TargetRootPrefix:  "opentofu/kubernetes/",
					HCLLocalAttribute: "cluster_name",
				},
				{
					Type:          dependencyRuleModuleImport,
					RootPrefixes:  []string{"opentofu/kubernetes/", "opentofu/seaweedfs/"},
					ModulePrefix:  "opentofu/hosts/",
					RequireMapped: true,
					Modules: map[string][]string{
						"opentofu/hosts/site/box": {"alpha"},
						"opentofu/hosts/site/raw": {},
					},
				},
				{
					Type: dependencyRuleProvider,
					Providers: map[string][]string{
						"azbuilder/terrakube":                      {"alpha"},
						"registry.tf.infra.goodkind.io/good/linux": {},
					},
				},
			})

			if _, err := catalog.targets(); err != nil {
				t.Fatalf("catalog.targets() = %v, want nil", err)
			}
		},
	)

	for _, tc := range []struct {
		name string
		rule dependencyRule
	}{
		{
			name: "unknown type",
			rule: dependencyRule{Type: "custom"},
		},
		{
			name: "file rule without file",
			rule: dependencyRule{Type: dependencyRuleFile, Requires: []string{"alpha"}},
		},
		{
			name: "file rule without requires",
			rule: dependencyRule{Type: dependencyRuleFile, File: "a.yaml"},
		},
		{
			name: "file rule with unknown required workspace",
			rule: dependencyRule{
				Type:     dependencyRuleFile,
				File:     "a.yaml",
				Requires: []string{"missing"},
			},
		},
		{
			name: "file rule with duplicate required workspace",
			rule: dependencyRule{
				Type:     dependencyRuleFile,
				File:     "a.yaml",
				Requires: []string{"alpha", "alpha"},
			},
		},
		{
			name: "file rule with unknown excluded workspace",
			rule: dependencyRule{
				Type:              dependencyRuleFile,
				File:              "a.yaml",
				Requires:          []string{"alpha"},
				ExcludeWorkspaces: []string{"missing"},
			},
		},
		{
			name: "file rule with prefix missing trailing slash",
			rule: dependencyRule{
				Type:                dependencyRuleFile,
				File:                "a.yaml",
				Requires:            []string{"alpha"},
				ExcludeRootPrefixes: []string{"opentofu/proxmox"},
			},
		},
		{
			name: "file rule with forbidden glob field",
			rule: dependencyRule{
				Type:     dependencyRuleFile,
				File:     "a.yaml",
				Requires: []string{"alpha"},
				Glob:     "*.yaml",
			},
		},
		{
			name: "file_glob rule with invalid glob syntax",
			rule: dependencyRule{Type: dependencyRuleFileGlob, Glob: "["},
		},
		{
			name: "file_glob rule with slash in glob",
			rule: dependencyRule{Type: dependencyRuleFileGlob, Glob: "sub/*.yaml"},
		},
		{
			name: "file_glob rule with slash in strip_suffix",
			rule: dependencyRule{
				Type:        dependencyRuleFileGlob,
				Glob:        "*.yaml",
				StripSuffix: "/.yaml",
			},
		},
		{
			name: "file_glob rule with forbidden requires",
			rule: dependencyRule{
				Type:     dependencyRuleFileGlob,
				Glob:     "*.yaml",
				Requires: []string{"alpha"},
			},
		},
		{
			name: "json_field_workspace without field",
			rule: dependencyRule{
				Type:             dependencyRuleJSONFieldWorkspace,
				File:             "tenant.json",
				TargetRootPrefix: "opentofu/kubernetes/",
			},
		},
		{
			name: "json_field_workspace without target_root_prefix slash",
			rule: dependencyRule{
				Type:             dependencyRuleJSONFieldWorkspace,
				File:             "tenant.json",
				Field:            "cluster",
				TargetRootPrefix: "opentofu/kubernetes",
			},
		},
		{
			name: "json_field_workspace with invalid hcl_local_attribute",
			rule: dependencyRule{
				Type:              dependencyRuleJSONFieldWorkspace,
				File:              "tenant.json",
				Field:             "cluster",
				TargetRootPrefix:  "opentofu/kubernetes/",
				HCLLocalAttribute: "123invalid",
			},
		},
		{
			name: "module_import require_mapped without module_prefix",
			rule: dependencyRule{
				Type:          dependencyRuleModuleImport,
				RequireMapped: true,
			},
		},
		{
			name: "module_import without modules or require_mapped",
			rule: dependencyRule{
				Type: dependencyRuleModuleImport,
			},
		},
		{
			name: "module_import module outside module_prefix",
			rule: dependencyRule{
				Type:         dependencyRuleModuleImport,
				ModulePrefix: "opentofu/hosts/",
				Modules: map[string][]string{
					"opentofu/modules/other": {"alpha"},
				},
			},
		},
		{
			name: "module_import with nil dependency list",
			rule: dependencyRule{
				Type: dependencyRuleModuleImport,
				Modules: map[string][]string{
					"opentofu/hosts/box": nil,
				},
			},
		},
		{
			name: "module_import with unknown dependency workspace",
			rule: dependencyRule{
				Type: dependencyRuleModuleImport,
				Modules: map[string][]string{
					"opentofu/hosts/box": {"missing"},
				},
			},
		},
		{
			name: "provider rule without providers",
			rule: dependencyRule{Type: dependencyRuleProvider},
		},
		{
			name: "provider rule with invalid provider source",
			rule: dependencyRule{
				Type: dependencyRuleProvider,
				Providers: map[string][]string{
					"single-segment": {"alpha"},
				},
			},
		},
		{
			name: "provider rule with uppercase provider source",
			rule: dependencyRule{
				Type: dependencyRuleProvider,
				Providers: map[string][]string{
					"AzBuilder/terrakube": {"alpha"},
				},
			},
		},
		{
			name: "provider rule with unknown workspace",
			rule: dependencyRule{
				Type: dependencyRuleProvider,
				Providers: map[string][]string{
					"azbuilder/terrakube": {"missing"},
				},
			},
		},
		{
			name: "provider rule with forbidden file field",
			rule: dependencyRule{
				Type: dependencyRuleProvider,
				File: "providers.tf",
				Providers: map[string][]string{
					"azbuilder/terrakube": {"alpha"},
				},
			},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				catalog := makeCatalog([]dependencyRule{tc.rule})
				if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
					t.Fatalf("catalog.targets() = %v, want errRegistry", err)
				}
			},
		)
	}
}

func writeRuleFixtureFile(t *testing.T, repoDir, relPath, content string) {
	t.Helper()

	fullPath := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeRuleFixtureCatalog(t *testing.T, repoDir string, catalog registry) {
	t.Helper()

	encoded, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	writeRuleFixtureFile(t, repoDir, registryPath, string(encoded))
}

func buildRuleDerivationFixture(t *testing.T) (string, registry) {
	t.Helper()

	repoDir := t.TempDir()
	enabled := true
	catalog := registry{
		Version: 1,
		DependencyRules: []dependencyRule{
			{
				Type:                dependencyRuleFile,
				File:                "secrets-access.yaml",
				Requires:            []string{"secrets-config"},
				ExcludeWorkspaces:   []string{"vp6670"},
				ExcludeRootPrefixes: []string{"opentofu/proxmox/access/"},
			},
			{
				Type:        dependencyRuleFileGlob,
				Glob:        "seaweedfs-*.yaml",
				StripSuffix: ".yaml",
			},
			{
				Type:              dependencyRuleJSONFieldWorkspace,
				File:              "k8s-tenant.json",
				Field:             "cluster",
				TargetRootPrefix:  "opentofu/kubernetes/",
				HCLLocalAttribute: "cluster_name",
			},
			{
				Type:          dependencyRuleModuleImport,
				RootPrefixes:  []string{"opentofu/kubernetes/", "opentofu/seaweedfs/"},
				ModulePrefix:  "opentofu/hosts/",
				RequireMapped: true,
				Modules: map[string][]string{
					"opentofu/hosts/collingwood/vp6670/guests": {
						"vp6670",
						"proxmox-access-vp6670",
					},
				},
			},
			{
				Type: dependencyRuleProvider,
				Providers: map[string][]string{
					"azbuilder/terrakube": {"terrakube-service"},
				},
			},
		},
		Apps: []application{
			{
				Name:       "configs",
				Repository: "agoodkind/configs",
				Deployments: []Target{
					{
						Name:        "vp6670",
						Root:        "opentofu/vp6670",
						WorkspaceID: "11111111-1111-4000-8000-111111111111",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "proxmox-access-vp6670",
						Root:        "opentofu/proxmox/access/vp6670",
						WorkspaceID: "22222222-2222-4000-8000-222222222222",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "secrets-service",
						Root:        "opentofu/secrets/service",
						WorkspaceID: "30000000-0000-4000-8000-000000000000",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "secrets-config",
						Root:        "opentofu/secrets/config",
						WorkspaceID: "33333333-3333-4000-8000-333333333333",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{"secrets-service"},
					},
					{
						Name:        "seaweedfs-collingwood",
						Root:        "opentofu/seaweedfs/collingwood",
						WorkspaceID: "44444444-4444-4000-8000-444444444444",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "kubernetes-infra-collingwood",
						Root:        "opentofu/kubernetes/infra/collingwood",
						WorkspaceID: "55555555-5555-4000-8000-555555555555",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "kubernetes-qa-suburban",
						Root:        "opentofu/kubernetes/qa/suburban",
						WorkspaceID: "66666666-6666-4000-8000-666666666666",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "terrakube-service",
						Root:        "opentofu/terrakube/service",
						WorkspaceID: "70000000-0000-4000-8000-000000000000",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "terrakube-workspaces",
						Root:        "opentofu/terrakube/workspaces",
						WorkspaceID: "71111111-1111-4000-8000-111111111111",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "app-infra",
						Root:        "opentofu/app/infra",
						WorkspaceID: "77777777-7777-4000-8000-777777777777",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "app-qa",
						Root:        "opentofu/app/qa",
						WorkspaceID: "88888888-8888-4000-8000-888888888888",
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
				},
			},
		},
	}

	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/hosts/collingwood/vp6670/guests/main.tf",
		`locals {}`,
	)
	writeRuleFixtureFile(t, repoDir, "opentofu/hosts/collingwood/vp6670/host/main.tf", `locals {}`)
	writeRuleFixtureFile(t, repoDir, "opentofu/vp6670/secrets-access.yaml", "vault: vp6670\n")
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/vp6670/wiring.tf",
		`module "host" { source = "../hosts/collingwood/vp6670/host" }`,
	)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/proxmox/access/vp6670/secrets-access.yaml",
		"vault: proxmox\n",
	)
	writeRuleFixtureFile(t, repoDir, "opentofu/proxmox/access/vp6670/main.tf", `locals {}`)
	writeRuleFixtureFile(t, repoDir, "opentofu/secrets/service/main.tf", `locals {}`)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/secrets/service/k8s-tenant.json",
		`{"cluster":"infra-custom"}`,
	)
	writeRuleFixtureFile(t, repoDir, "opentofu/secrets/config/main.tf", `locals {}`)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/seaweedfs/collingwood/secrets-access.yaml",
		"vault: seaweedfs\n",
	)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/seaweedfs/collingwood/wiring.tf",
		`module "guests" { source = "../../hosts/collingwood/vp6670/guests" }`,
	)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/kubernetes/infra/collingwood/tenants.tf",
		`locals { cluster_name = "infra-custom" }`,
	)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/kubernetes/infra/collingwood/wiring.tf",
		`module "guests" { source = "../../../hosts/collingwood/vp6670/guests" }`,
	)
	writeRuleFixtureFile(t, repoDir, "opentofu/kubernetes/qa/suburban/main.tf", `locals {}`)
	writeRuleFixtureFile(t, repoDir, "opentofu/terrakube/service/main.tf", `locals {}`)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/terrakube/service/k8s-tenant.json",
		`{"cluster":"infra-custom"}`,
	)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/terrakube/workspaces/secrets-access.yaml",
		"vault: terrakube\n",
	)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/terrakube/workspaces/providers.tf",
		"terraform {\n  required_providers {\n    terrakube = { source = \"azbuilder/terrakube\", version = \">= 0.35.1\" }\n  }\n}\n",
	)
	writeRuleFixtureFile(t, repoDir, "opentofu/app/infra/main.tf", `locals {}`)
	writeRuleFixtureFile(t, repoDir, "opentofu/app/infra/secrets-access.yaml", "vault: app\n")
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/app/infra/seaweedfs-collingwood.yaml",
		"bucket: app\n",
	)
	writeRuleFixtureFile(
		t,
		repoDir,
		"opentofu/app/infra/k8s-tenant.json",
		`{"cluster":"infra-custom"}`,
	)
	writeRuleFixtureFile(t, repoDir, "opentofu/app/qa/main.tf", `locals {}`)
	writeRuleFixtureFile(t, repoDir, "opentofu/app/qa/k8s-tenant.json", `{"cluster":"qa"}`)

	writeRuleFixtureCatalog(t, repoDir, catalog)

	return repoDir, catalog
}

func TestValidateEnrollmentInputsAutoDerivesDependencies(t *testing.T) {
	t.Run(
		"passes when rule-derived dependencies are omitted from depends_on",
		func(t *testing.T) {
			repoDir, _ := buildRuleDerivationFixture(t)

			if err := ValidateEnrollmentInputs(t.Context(), repoDir); err != nil {
				t.Fatalf("ValidateEnrollmentInputs() = %v, want nil", err)
			}
		},
	)

	t.Run(
		"rejects manual depends_on entries already derived by rules",
		func(t *testing.T) {
			repoDir, catalog := buildRuleDerivationFixture(t)
			catalog.Apps[0].Deployments[8].DependsOn = []string{"terrakube-service"}
			catalog.Apps[0].Deployments[9].DependsOn = []string{
				"secrets-config",
				"seaweedfs-collingwood",
			}
			writeRuleFixtureCatalog(t, repoDir, catalog)

			err := ValidateEnrollmentInputs(t.Context(), repoDir)
			if !errors.Is(err, errDependencyRule) {
				t.Fatalf("ValidateEnrollmentInputs() = %v, want errDependencyRule", err)
			}

			for _, expected := range []string{
				"workspace terrakube-workspaces must not list terrakube-service in depends_on because it is already derived from provider azbuilder/terrakube",
				"workspace app-infra must not list secrets-config in depends_on because it is already derived from opentofu/app/infra/secrets-access.yaml",
				"workspace app-infra must not list seaweedfs-collingwood in depends_on because it is already derived from opentofu/app/infra/seaweedfs-collingwood.yaml",
			} {
				if !strings.Contains(err.Error(), expected) {
					t.Errorf("error missing %q:\n%v", expected, err)
				}
			}
		},
	)

	t.Run(
		"rejects unmapped module under module_prefix when require_mapped is true",
		func(t *testing.T) {
			repoDir, _ := buildRuleDerivationFixture(t)
			writeRuleFixtureFile(t, repoDir, "opentofu/hosts/suburban/newbox/main.tf", `locals {}`)
			writeRuleFixtureFile(
				t,
				repoDir,
				"opentofu/kubernetes/qa/suburban/wiring.tf",
				`module "newbox" { source = "../../../hosts/suburban/newbox" }`,
			)

			err := ValidateEnrollmentInputs(t.Context(), repoDir)
			if !errors.Is(err, errDependencyRule) ||
				!strings.Contains(
					err.Error(),
					"workspace kubernetes-qa-suburban imports unmapped module opentofu/hosts/suburban/newbox",
				) {
				t.Fatalf("ValidateEnrollmentInputs() = %v, want unmapped module error", err)
			}
		},
	)

	t.Run(
		"rejects unknown derived workspace and derived self-dependency",
		func(t *testing.T) {
			repoDir, _ := buildRuleDerivationFixture(t)
			writeRuleFixtureFile(
				t,
				repoDir,
				"opentofu/app/qa/seaweedfs-unknown.yaml",
				"bucket: x\n",
			)
			writeRuleFixtureFile(
				t,
				repoDir,
				"opentofu/seaweedfs/collingwood/seaweedfs-collingwood.yaml",
				"bucket: self\n",
			)

			err := ValidateEnrollmentInputs(t.Context(), repoDir)
			if !errors.Is(err, errDependencyRule) {
				t.Fatalf("ValidateEnrollmentInputs() = %v, want errDependencyRule", err)
			}

			if !strings.Contains(
				err.Error(),
				"workspace app-qa derived unknown dependency seaweedfs-unknown",
			) {
				t.Errorf("missing unknown derived workspace error:\n%v", err)
			}

			if !strings.Contains(
				err.Error(),
				"workspace seaweedfs-collingwood derived self-dependency",
			) {
				t.Errorf("missing derived self-dependency error:\n%v", err)
			}
		},
	)

	t.Run(
		"rejects cycle created by combining manual and derived dependencies",
		func(t *testing.T) {
			repoDir, catalog := buildRuleDerivationFixture(t)
			// secrets-config manually depends on secrets-service, which derives
			// kubernetes-infra-collingwood; making kubernetes-infra-collingwood
			// depend on secrets-config closes a cycle.
			writeRuleFixtureFile(
				t,
				repoDir,
				"opentofu/kubernetes/infra/collingwood/secrets-access.yaml",
				"vault: cycle\n",
			)
			writeRuleFixtureCatalog(t, repoDir, catalog)

			err := ValidateEnrollmentInputs(t.Context(), repoDir)
			if !errors.Is(err, errDependencyRule) ||
				!strings.Contains(err.Error(), "cycle") {
				t.Fatalf("ValidateEnrollmentInputs() = %v, want cycle error", err)
			}
		},
	)

	t.Run(
		"rejects missing json field and ambiguous json workspace resolution",
		func(t *testing.T) {
			repoDir, _ := buildRuleDerivationFixture(t)
			writeRuleFixtureFile(
				t,
				repoDir,
				"opentofu/app/qa/k8s-tenant.json",
				`{"namespace":"qa"}`,
			)
			writeRuleFixtureFile(
				t,
				repoDir,
				"opentofu/app/infra/k8s-tenant.json",
				`{"cluster":"unknown"}`,
			)

			err := ValidateEnrollmentInputs(t.Context(), repoDir)
			if !errors.Is(err, errDependencyRule) {
				t.Fatalf("ValidateEnrollmentInputs() = %v, want errDependencyRule", err)
			}

			if !strings.Contains(
				err.Error(),
				`opentofu/app/qa/k8s-tenant.json is missing a non-empty string "cluster" field`,
			) {
				t.Errorf("missing missing-field error:\n%v", err)
			}

			if !strings.Contains(
				err.Error(),
				`could not resolve unique workspace under opentofu/kubernetes/ for cluster "unknown"`,
			) {
				t.Errorf("missing unresolved-workspace error:\n%v", err)
			}
		},
	)
}

func TestReadEnrollmentDerivesAndDropsDependenciesFromGitCommits(t *testing.T) {
	repoDir, _ := buildRuleDerivationFixture(t)

	repo, err := git.PlainInit(repoDir, false)
	if err != nil {
		t.Fatal(err)
	}

	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	commitAll := func(message string) plumbing.Hash {
		t.Helper()

		if _, err := worktree.Add("."); err != nil {
			t.Fatal(err)
		}

		hash, err := worktree.Commit(
			message,
			&git.CommitOptions{
				All: true,
				Author: &object.Signature{
					Name:  "Test",
					Email: "test@example.invalid",
					When:  time.Now(),
				},
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		ref := plumbing.NewHashReference(plumbing.NewRemoteReferenceName("origin", "main"), hash)
		if err := repo.Storer.SetReference(ref); err != nil {
			t.Fatal(err)
		}

		return hash
	}

	commitAll("initial enrollment with rules")

	loaded, err := readEnrollment(t.Context(), repoDir)
	if err != nil {
		t.Fatalf("readEnrollment() = %v, want nil", err)
	}

	depsByName := make(map[string][]string, len(loaded.targets))
	for _, target := range loaded.targets {
		depsByName[target.Name] = target.DependsOn
	}

	wantInitial := map[string][]string{
		"vp6670":                {},
		"proxmox-access-vp6670": {},
		"secrets-service":       {"kubernetes-infra-collingwood"},
		"secrets-config":        {"secrets-service"},
		"seaweedfs-collingwood": {"proxmox-access-vp6670", "secrets-config", "vp6670"},
		"kubernetes-infra-collingwood": {
			"proxmox-access-vp6670",
			"vp6670",
		},
		"kubernetes-qa-suburban": {},
		"terrakube-service":      {"kubernetes-infra-collingwood"},
		"terrakube-workspaces":   {"secrets-config", "terrakube-service"},
		"app-infra": {
			"kubernetes-infra-collingwood",
			"seaweedfs-collingwood",
			"secrets-config",
		},
		"app-qa": {"kubernetes-qa-suburban"},
	}

	for name, want := range wantInitial {
		if !slices.Equal(depsByName[name], want) {
			t.Errorf("initial %s depends_on = %v, want %v", name, depsByName[name], want)
		}
	}

	// Removing a manifest and a module import drops those dependencies automatically
	// without editing enrollments.json.
	if _, err := worktree.Remove("opentofu/app/infra/seaweedfs-collingwood.yaml"); err != nil {
		t.Fatal(err)
	}

	writeRuleFixtureFile(t, repoDir, "opentofu/seaweedfs/collingwood/wiring.tf", `locals {}`)
	commitAll("remove seaweedfs manifest and host module import")

	updated, err := readEnrollment(t.Context(), repoDir)
	if err != nil {
		t.Fatalf("readEnrollment() after removal = %v, want nil", err)
	}

	updatedByName := make(map[string][]string, len(updated.targets))
	for _, target := range updated.targets {
		updatedByName[target.Name] = target.DependsOn
	}

	wantAppInfra := []string{"kubernetes-infra-collingwood", "secrets-config"}
	if !slices.Equal(updatedByName["app-infra"], wantAppInfra) {
		t.Errorf(
			"app-infra depends_on after removal = %v, want %v",
			updatedByName["app-infra"],
			wantAppInfra,
		)
	}

	wantSeaweed := []string{"secrets-config"}
	if !slices.Equal(updatedByName["seaweedfs-collingwood"], wantSeaweed) {
		t.Errorf(
			"seaweedfs-collingwood depends_on after removal = %v, want %v",
			updatedByName["seaweedfs-collingwood"],
			wantSeaweed,
		)
	}
}
