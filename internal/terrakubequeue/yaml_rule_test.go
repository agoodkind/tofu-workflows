package terrakubequeue

import (
	"context"
	"errors"
	"testing"
)

const (
	yamlRuleTestGammaWSID = "33333333-3333-4000-8000-333333333333"
	yamlRuleTestDeltaWSID = "44444444-4444-4000-8000-444444444444"
)

type yamlFakeRuleSource struct {
	files map[string][]byte
}

func (source yamlFakeRuleSource) readDir(_ context.Context, _ string) ([]ruleDirEntry, error) {
	return nil, nil
}

func (source yamlFakeRuleSource) readFile(
	_ context.Context,
	relPath string,
) ([]byte, bool, error) {
	data, ok := source.files[relPath]

	return data, ok, nil
}

func (source yamlFakeRuleSource) moduleDirs(_ context.Context, _ Target) ([]string, error) {
	return nil, nil
}

func TestYAMLFieldRequiresValidation(t *testing.T) {
	enabled := true
	targets := []Target{
		{
			Name:        "secrets-workspaces",
			Root:        "opentofu/secrets/workspaces",
			WorkspaceID: submitTestAlphaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "secrets-protected",
			Root:        "opentofu/secrets/protected",
			WorkspaceID: submitTestBetaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "secrets-config",
			Root:        "opentofu/secrets/config",
			WorkspaceID: yamlRuleTestGammaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
	}

	validRule := dependencyRule{
		Type:         dependencyRuleYAMLFieldRequires,
		File:         "secrets-access.yaml",
		Field:        "tier",
		DefaultValue: "ordinary",
		Values: map[string][]string{
			"ordinary":  {"secrets-workspaces"},
			"protected": {"secrets-protected"},
			"control":   {"secrets-config"},
		},
	}
	if !validDependencyRules([]dependencyRule{validRule}, targets) {
		t.Fatal("expected valid yaml_field_requires rule")
	}

	for _, tc := range []struct {
		name string
		rule dependencyRule
	}{
		{
			name: "missing file",
			rule: dependencyRule{
				Type:   dependencyRuleYAMLFieldRequires,
				Field:  "tier",
				Values: map[string][]string{"ordinary": {"secrets-workspaces"}},
			},
		},
		{
			name: "missing field",
			rule: dependencyRule{
				Type:   dependencyRuleYAMLFieldRequires,
				File:   "secrets-access.yaml",
				Values: map[string][]string{"ordinary": {"secrets-workspaces"}},
			},
		},
		{
			name: "empty values",
			rule: dependencyRule{
				Type:  dependencyRuleYAMLFieldRequires,
				File:  "secrets-access.yaml",
				Field: "tier",
			},
		},
		{
			name: "unmapped default value",
			rule: dependencyRule{
				Type:         dependencyRuleYAMLFieldRequires,
				File:         "secrets-access.yaml",
				Field:        "tier",
				DefaultValue: "unknown",
				Values:       map[string][]string{"ordinary": {"secrets-workspaces"}},
			},
		},
		{
			name: "unknown workspace target",
			rule: dependencyRule{
				Type:   dependencyRuleYAMLFieldRequires,
				File:   "secrets-access.yaml",
				Field:  "tier",
				Values: map[string][]string{"ordinary": {"does-not-exist"}},
			},
		},
		{
			name: "disallowed requires field",
			rule: dependencyRule{
				Type:     dependencyRuleYAMLFieldRequires,
				File:     "secrets-access.yaml",
				Field:    "tier",
				Requires: []string{"secrets-workspaces"},
				Values:   map[string][]string{"ordinary": {"secrets-workspaces"}},
			},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				if validDependencyRules([]dependencyRule{tc.rule}, targets) {
					t.Fatalf("expected invalid rule for %s", tc.name)
				}
			},
		)
	}
}

func TestYAMLFieldRequiresResolution(t *testing.T) {
	enabled := true
	targets := []Target{
		{
			Name:        "secrets-workspaces",
			Root:        "opentofu/secrets/workspaces",
			WorkspaceID: submitTestAlphaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "secrets-protected",
			Root:        "opentofu/secrets/protected",
			WorkspaceID: submitTestBetaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "secrets-config",
			Root:        "opentofu/secrets/config",
			WorkspaceID: yamlRuleTestGammaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "shop-web",
			Root:        "opentofu/shop/web",
			WorkspaceID: yamlRuleTestDeltaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "metal-host",
			Root:        "opentofu/metal/host",
			WorkspaceID: submitTestDisabledWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
	}

	rules := []dependencyRule{
		{
			Type:         dependencyRuleYAMLFieldRequires,
			File:         "secrets-access.yaml",
			Field:        "tier",
			DefaultValue: "ordinary",
			Values: map[string][]string{
				"ordinary":  {"secrets-workspaces"},
				"protected": {"secrets-protected"},
				"control":   {"secrets-config"},
			},
		},
	}

	source := yamlFakeRuleSource{
		files: map[string][]byte{
			"opentofu/secrets/workspaces/secrets-access.yaml": []byte(
				"workspace: secrets-workspaces\ntier: control # managed by secrets-config\n",
			),
			"opentofu/secrets/protected/secrets-access.yaml": []byte(
				"workspace: secrets-protected\ntier: \"control\"\n",
			),
			"opentofu/shop/web/secrets-access.yaml": []byte(
				"workspace: shop-web\nread:\n  - shop\n",
			),
			"opentofu/metal/host/secrets-access.yaml": []byte(
				"workspace: metal-host\ntier: 'protected'\n",
			),
		},
	}

	resolved, err := resolveDependencyRules(t.Context(), source, targets, rules)
	if err != nil {
		t.Fatalf("resolveDependencyRules() error = %v", err)
	}

	byName := map[string][]string{}

	for _, target := range resolved {
		byName[target.Name] = target.DependsOn
	}

	want := map[string]string{
		"shop-web":           "secrets-workspaces",
		"metal-host":         "secrets-protected",
		"secrets-workspaces": "secrets-config",
		"secrets-protected":  "secrets-config",
	}
	for ws, expectedDep := range want {
		if len(byName[ws]) != 1 || byName[ws][0] != expectedDep {
			t.Fatalf("%s deps = %v, want [%s]", ws, byName[ws], expectedDep)
		}
	}

	badSource := yamlFakeRuleSource{
		files: map[string][]byte{
			"opentofu/shop/web/secrets-access.yaml": []byte("workspace: shop-web\ntier: bogus\n"),
		},
	}
	if _, err := resolveDependencyRules(t.Context(), badSource, targets, rules); !errors.Is(
		err,
		errDependencyRule,
	) {
		t.Fatalf("unmapped tier error = %v, want errDependencyRule", err)
	}

	noDefaultRules := []dependencyRule{
		{
			Type:   dependencyRuleYAMLFieldRequires,
			File:   "secrets-access.yaml",
			Field:  "tier",
			Values: map[string][]string{"ordinary": {"secrets-workspaces"}},
		},
	}
	missingFieldSource := yamlFakeRuleSource{
		files: map[string][]byte{
			"opentofu/shop/web/secrets-access.yaml": []byte("workspace: shop-web\n"),
		},
	}
	if _, err := resolveDependencyRules(
		t.Context(),
		missingFieldSource,
		targets,
		noDefaultRules,
	); !errors.Is(err, errDependencyRule) {
		t.Fatalf("missing required field error = %v, want errDependencyRule", err)
	}
}
