package terrakubequeue

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

const (
	testGammaWSID       = "33333333-3333-4000-8000-333333333333"
	testDeltaWSID       = "44444444-4444-4000-8000-444444444444"
	testOrdinaryApplyID = "10000000-0000-4000-8000-000000000001"
	testOrdinaryPlanID  = "10000000-0000-4000-8000-000000000002"
	testStrictApplyID   = "20000000-0000-4000-8000-000000000001"
	testStrictPlanID    = "20000000-0000-4000-8000-000000000002"
	testStrictRevPlanID = "20000000-0000-4000-8000-000000000003"
	testStrictRevAppID  = "20000000-0000-4000-8000-000000000004"
)

func TestTemplatePairValidation(t *testing.T) {
	base := TerrakubeConfig{
		APIURL:         "https://api.tf.example/api/v1",
		OrganizationID: submitTestOrgID,
	}

	validPairs := []TemplatePair{
		{Apply: testOrdinaryApplyID, Plan: testOrdinaryPlanID},
		{
			Apply:         testStrictApplyID,
			Plan:          testStrictPlanID,
			Protected:     true,
			ReviewedPlan:  testStrictRevPlanID,
			ReviewedApply: testStrictRevAppID,
		},
	}

	cfg := base
	cfg.Templates = validPairs
	if !cfg.valid() {
		t.Fatal("expected valid multi-template config")
	}

	for _, tc := range []struct {
		name  string
		pairs []TemplatePair
	}{
		{
			name:  "apply equals plan",
			pairs: []TemplatePair{{Apply: testOrdinaryApplyID, Plan: testOrdinaryApplyID}},
		},
		{
			name: "duplicate apply template",
			pairs: []TemplatePair{
				{Apply: testOrdinaryApplyID, Plan: testOrdinaryPlanID},
				{Apply: testOrdinaryApplyID, Plan: testStrictPlanID},
			},
		},
		{
			name: "unprotected pair with reviewed templates",
			pairs: []TemplatePair{
				{
					Apply:         testOrdinaryApplyID,
					Plan:          testOrdinaryPlanID,
					ReviewedPlan:  testStrictRevPlanID,
					ReviewedApply: testStrictRevAppID,
				},
			},
		},
		{
			name: "only reviewed plan set",
			pairs: []TemplatePair{
				{
					Apply:        testStrictApplyID,
					Plan:         testStrictPlanID,
					Protected:    true,
					ReviewedPlan: testStrictRevPlanID,
				},
			},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				invalid := base
				invalid.Templates = tc.pairs
				if invalid.valid() {
					t.Fatalf("expected invalid config for %s", tc.name)
				}
			},
		)
	}
}

func TestCriticalInfraClosureWithRuntimeDependsOnAndSharedServices(t *testing.T) {
	enabled := true
	targets := []Target{
		{
			Name:        "runner-config",
			Root:        "opentofu/runner/config",
			WorkspaceID: submitTestAlphaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"runner-service", "keys-protected"},
		},
		{
			Name:        "runner-service",
			Root:        "opentofu/runner/service",
			WorkspaceID: submitTestBetaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"core-cluster", "keys-protected", "shared-dns"},
		},
		{
			Name:        "keys-protected",
			Root:        "opentofu/keys/protected",
			WorkspaceID: testGammaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"keys-config"},
		},
		{
			Name:        "keys-config",
			Root:        "opentofu/keys/config",
			WorkspaceID: testDeltaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"keys-service"},
		},
		{
			Name:        "keys-service",
			Root:        "opentofu/keys/service",
			WorkspaceID: submitTestDisabledWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"core-cluster"},
		},
		{
			Name:        "core-cluster",
			Root:        "opentofu/core/cluster",
			WorkspaceID: testOrdinaryApplyID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"core-vms"},
		},
		{
			Name:             "core-vms",
			Root:             "opentofu/core/vms",
			WorkspaceID:      testOrdinaryPlanID,
			Enabled:          &enabled,
			Shared:           []string{},
			DependsOn:        []string{},
			RuntimeDependsOn: []string{"metal-host"},
		},
		{
			Name:        "metal-host",
			Root:        "opentofu/metal/host",
			WorkspaceID: testStrictApplyID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"keys-protected"},
		},
		{
			Name:        "shared-dns",
			Root:        "opentofu/shared/dns",
			WorkspaceID: testStrictPlanID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "shop-web",
			Root:        "opentofu/shop/web",
			WorkspaceID: testStrictRevPlanID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{"shared-dns"},
		},
	}

	if !validDependencyGraph(targets) {
		t.Fatal("expected acyclic apply DAG despite runtime_depends_on")
	}

	cfg := &CriticalInfraConfig{
		Roots:          []string{"runner-config"},
		SharedServices: []string{"shared-dns"},
	}
	if !validCriticalInfra(cfg, targets) {
		t.Fatal("expected valid critical infra config")
	}

	critical := computeCriticalWorkspaces(targets, cfg)

	for _, want := range []string{
		"runner-config",
		"runner-service",
		"keys-protected",
		"keys-config",
		"keys-service",
		"core-cluster",
		"core-vms",
		"metal-host",
	} {
		if !critical[want] {
			t.Fatalf("expected %s to be critical, got %v", want, critical)
		}
	}

	for _, notWant := range []string{"shared-dns", "shop-web"} {
		if critical[notWant] {
			t.Fatalf("did not expect %s to be critical", notWant)
		}
	}
}

func TestYAMLFieldRequiresRule(t *testing.T) {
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
			WorkspaceID: testGammaWSID,
			Enabled:     &enabled,
			Shared:      []string{},
			DependsOn:   []string{},
		},
		{
			Name:        "shop-web",
			Root:        "opentofu/shop/web",
			WorkspaceID: testDeltaWSID,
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

	if !validDependencyRules(rules, targets) {
		t.Fatal("expected valid yaml_field_requires rule")
	}

	src := fakeRuleSource{
		files: map[string][]byte{
			"opentofu/secrets/workspaces/secrets-access.yaml": []byte(
				"workspace: secrets-workspaces\ntier: control # comment\n",
			),
			"opentofu/secrets/protected/secrets-access.yaml": []byte(
				"workspace: secrets-protected\ntier: \"control\"\n",
			),
			"opentofu/shop/web/secrets-access.yaml": []byte(
				"workspace: shop-web\nread:\n  - shop\n",
			),
			"opentofu/metal/host/secrets-access.yaml": []byte(
				"workspace: metal-host\ntier: protected\n",
			),
		},
	}

	resolved, err := resolveDependencyRules(t.Context(), src, targets, rules)
	if err != nil {
		t.Fatalf("resolveDependencyRules() error = %v", err)
	}

	byName := map[string][]string{}

	for _, target := range resolved {
		byName[target.Name] = target.DependsOn
	}

	if len(byName["shop-web"]) != 1 || byName["shop-web"][0] != "secrets-workspaces" {
		t.Fatalf("shop-web deps = %v, want [secrets-workspaces]", byName["shop-web"])
	}

	if len(byName["metal-host"]) != 1 || byName["metal-host"][0] != "secrets-protected" {
		t.Fatalf("metal-host deps = %v, want [secrets-protected]", byName["metal-host"])
	}

	if len(byName["secrets-workspaces"]) != 1 ||
		byName["secrets-workspaces"][0] != "secrets-config" {
		t.Fatalf(
			"secrets-workspaces deps = %v, want [secrets-config]",
			byName["secrets-workspaces"],
		)
	}

	if len(byName["secrets-protected"]) != 1 || byName["secrets-protected"][0] != "secrets-config" {
		t.Fatalf("secrets-protected deps = %v, want [secrets-config]", byName["secrets-protected"])
	}
}

func TestVerifyDirectWorkspaceRequiresProtectedTemplateForCriticalWorkspace(t *testing.T) {
	allowed := map[string]TemplatePair{
		testOrdinaryApplyID: {Apply: testOrdinaryApplyID, Plan: testOrdinaryPlanID},
		testStrictApplyID:   {Apply: testStrictApplyID, Plan: testStrictPlanID, Protected: true},
	}

	newClient := func(defaultTemplate string) apiClient {
		return apiClient{
			BaseURL:      "https://api.tf.example/api/v1",
			Organization: submitTestOrgID,
			Workspace:    submitTestAlphaWSID,
			Template:     testOrdinaryPlanID,
			Token: func(_ context.Context, _ string) (string, error) {
				return "token", nil
			},
			Client: &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					body := `{"data":{"type":"workspace","id":"` + submitTestAlphaWSID +
						`","attributes":{"branch":"main","source":"https://github.com/org/repo.git","defaultTemplate":"` +
						defaultTemplate + `","restrictApplyToConfiguredBranch":false}}}`

					return jsonResponse(http.StatusOK, body), nil
				}),
			},
		}
	}

	if _, err := newClient(testOrdinaryApplyID).verifyDirectWorkspace(
		t.Context(),
		"https://github.com/org/repo",
		allowed,
		true,
	); !errors.Is(err, errUnprotectedCriticalWorkspace) {
		t.Fatalf(
			"verifyDirectWorkspace(ordinary, critical) = %v, want errUnprotectedCriticalWorkspace",
			err,
		)
	}

	pair, err := newClient(testStrictApplyID).verifyDirectWorkspace(
		t.Context(),
		"https://github.com/org/repo",
		allowed,
		true,
	)
	if err != nil || pair.Plan != testStrictPlanID {
		t.Fatalf("verifyDirectWorkspace(strict, critical) = %+v, %v", pair, err)
	}
}

type fakeRuleSource struct {
	files map[string][]byte
}

func (f fakeRuleSource) readDir(_ context.Context, _ string) ([]ruleDirEntry, error) {
	return nil, nil
}

func (f fakeRuleSource) readFile(_ context.Context, relPath string) ([]byte, bool, error) {
	data, ok := f.files[relPath]

	return data, ok, nil
}

func (f fakeRuleSource) moduleDirs(_ context.Context, _ Target) ([]string, error) {
	return nil, nil
}

func TestPerWorkspaceTemplateSelectionForOrdinaryAndProtected(t *testing.T) {
	templates := map[string]TemplatePair{
		testOrdinaryApplyID: {Apply: testOrdinaryApplyID, Plan: testOrdinaryPlanID},
		testStrictApplyID: {
			Apply:         testStrictApplyID,
			Plan:          testStrictPlanID,
			Protected:     true,
			ReviewedPlan:  testStrictRevPlanID,
			ReviewedApply: testStrictRevAppID,
		},
	}

	service := Service{}
	planCfg := planConfig{
		reviewed:  true,
		templates: templates,
		workspaceTemplates: map[string]TemplatePair{
			submitTestAlphaWSID: templates[testOrdinaryApplyID],
			submitTestBetaWSID:  templates[testStrictApplyID],
		},
	}

	if got := service.planAPIClient(
		planCfg,
		submitTestAlphaWSID,
	).Template; got != testOrdinaryPlanID {
		t.Fatalf("ordinary plan template with reviewed=true = %q, want %q", got, testOrdinaryPlanID)
	}

	if got := service.planAPIClient(
		planCfg,
		submitTestBetaWSID,
	).Template; got != testStrictRevPlanID {
		t.Fatalf(
			"protected plan template with reviewed=true = %q, want %q",
			got,
			testStrictRevPlanID,
		)
	}

	planCfg.reviewed = false
	if got := service.planAPIClient(planCfg, submitTestBetaWSID).Template; got != testStrictPlanID {
		t.Fatalf("protected plan template with reviewed=false = %q, want %q", got, testStrictPlanID)
	}

	submitCfg := submitConfig{
		templates: templates,
		workspaceTemplates: map[string]TemplatePair{
			submitTestAlphaWSID: templates[testOrdinaryApplyID],
			submitTestBetaWSID:  templates[testStrictApplyID],
		},
	}

	if rp, ra := resolveReviewedTemplatesForWorkspace(submitCfg, submitTestAlphaWSID); rp != "" ||
		ra != "" {
		t.Fatalf("ordinary reviewed templates = (%q, %q), want empty", rp, ra)
	}

	if rp, ra := resolveReviewedTemplatesForWorkspace(
		submitCfg,
		submitTestBetaWSID,
	); rp != testStrictRevPlanID ||
		ra != testStrictRevAppID {
		t.Fatalf(
			"protected reviewed templates = (%q, %q), want (%q, %q)",
			rp,
			ra,
			testStrictRevPlanID,
			testStrictRevAppID,
		)
	}
}
