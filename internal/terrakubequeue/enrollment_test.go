package terrakubequeue

import (
	"errors"
	"slices"
	"strings"
	"testing"

	strictjson "sigs.k8s.io/json"
)

func TestEnrollmentRejectsOverlappingDeploymentAuthority(t *testing.T) {
	enabled := true
	makeTarget := func(name string) Target {
		return Target{
			Name:        name,
			Root:        "opentofu/" + name,
			Branch:      "terrakube/" + name,
			Environment: "terrakube-" + name,
			Enabled:     &enabled,
			Shared:      []string{"common"},
			DependsOn:   []string{},
		}
	}
	first := makeTarget("first")

	for _, tc := range []struct {
		name  string
		alter func(*application)
	}{
		{"repository", func(app *application) { app.Repository = "ORG/FIRST" }},
		{
			"environment",
			func(app *application) { app.Deployments[0].Environment = first.Environment },
		},
		{"promotion branch", func(app *application) { app.Deployments[0].Branch = first.Branch }},
		{"nested root", func(app *application) { app.Deployments[0].Root = first.Root + "/nested" }},
		{
			"outside repository",
			func(app *application) { app.Deployments[0].Root = "opentofu/../different" },
		},
		{
			"cross target input",
			func(app *application) { app.Deployments[0].Shared = []string{first.Root + "/files"} },
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				catalog := registry{
					Version: 1,
					Apps: []application{
						{Name: "first", Repository: "org/first", Deployments: []Target{first}},
						{
							Name:        "second",
							Repository:  "org/second",
							Deployments: []Target{makeTarget("second")},
						},
					},
				}
				entries, err := catalog.targets()
				if err != nil || len(entries) != 2 ||
					!slices.Equal(entries[1].Shared, []string{"common"}) {
					t.Fatalf("independent entries: %v", err)
				}

				tc.alter(&catalog.Apps[1])
				if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
					t.Fatalf("accepted conflicting entry: %v", err)
				}
			},
		)
	}
}

func TestEnrollmentAcceptsDirectWorkspaceIDWithoutPromotionBranch(t *testing.T) {
	enabled := true
	firstID := "11111111-1111-4000-8000-111111111111"
	secondID := "22222222-2222-4000-8000-222222222222"

	catalog := registry{
		Version: 1,
		Apps: []application{
			{
				Name:       "configs",
				Repository: "org/configs",
				Deployments: []Target{
					{
						Name:        "alpha",
						Root:        "opentofu/alpha",
						WorkspaceID: firstID,
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
					{
						Name:        "beta",
						Root:        "opentofu/beta",
						WorkspaceID: secondID,
						Enabled:     &enabled,
						Shared:      []string{},
						DependsOn:   []string{},
					},
				},
			},
		},
	}

	entries, err := catalog.targets()
	if err != nil || len(entries) != 2 || entries[0].WorkspaceID != firstID {
		t.Fatalf("direct workspace entries: %v (%v)", entries, err)
	}

	catalog.Apps[0].Deployments[1].WorkspaceID = firstID
	if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
		t.Fatalf("accepted duplicate workspace_id: %v", err)
	}

	catalog.Apps[0].Deployments[1].WorkspaceID = "not-a-uuid"
	if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
		t.Fatalf("accepted non-canonical workspace_id: %v", err)
	}
}

func TestEnrollmentTerrakubeConfigValidation(t *testing.T) {
	enabled := true
	validOrgID := "7efc00c8-a0b2-457b-bc78-61cf48a59871"
	validTemplateID := "c257b944-b2ab-4ab7-b089-29451055ae75"
	validPlanTemplateID := "d368ca55-c3bc-4bc8-a190-30562166bf86"
	validWorkspaceID := "11111111-1111-4000-8000-111111111111"

	rawValid := `{"version":1,"terrakube":{"api_url":"https://terrakube.example.invalid/api/v1","organization_id":"` +
		validOrgID + `","template_id":"` + validTemplateID +
		`","dashboard_url":"https://dashboard.example.invalid","plan_template_id":"` +
		validPlanTemplateID +
		`"},"apps":[{"name":"configs","repository":"org/configs","deployments":[{"name":"alpha","root":"opentofu/alpha","workspace_id":"` +
		validWorkspaceID + `","enabled":true,"shared_inputs":[],"depends_on":[]}]}]}`

	var decoded registry
	issues, decodeErr := strictjson.UnmarshalStrict([]byte(rawValid), &decoded)
	if err := errors.Join(append(issues, decodeErr)...); err != nil {
		t.Fatalf("strict unmarshal valid terrakube config: %v", err)
	}

	if decoded.Terrakube == nil ||
		decoded.Terrakube.APIURL != "https://terrakube.example.invalid/api/v1" ||
		decoded.Terrakube.OrganizationID != validOrgID ||
		decoded.Terrakube.TemplateID != validTemplateID ||
		decoded.Terrakube.DashboardURL != "https://dashboard.example.invalid" ||
		decoded.Terrakube.PlanTemplateID != validPlanTemplateID {
		t.Fatalf("decoded terrakube config = %+v", decoded.Terrakube)
	}

	if _, err := decoded.targets(); err != nil {
		t.Fatalf("valid https terrakube config rejected: %v", err)
	}

	makeCatalog := func(cfg *TerrakubeConfig) registry {
		return registry{
			Version:   1,
			Terrakube: cfg,
			Apps: []application{
				{
					Name:       "configs",
					Repository: "org/configs",
					Deployments: []Target{
						{
							Name:        "alpha",
							Root:        "opentofu/alpha",
							WorkspaceID: validWorkspaceID,
							Enabled:     &enabled,
							Shared:      []string{},
							DependsOn:   []string{},
						},
					},
				},
			},
		}
	}

	validHTTP := makeCatalog(&TerrakubeConfig{
		APIURL:         "http://localhost:8080/api/v1",
		OrganizationID: validOrgID,
		TemplateID:     validTemplateID,
	})
	if _, err := validHTTP.targets(); err != nil {
		t.Fatalf("valid http terrakube config rejected: %v", err)
	}

	for _, tc := range []struct {
		name string
		cfg  TerrakubeConfig
	}{
		{
			name: "missing api_url",
			cfg: TerrakubeConfig{
				APIURL:         "",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
			},
		},
		{
			name: "missing organization_id",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: "",
				TemplateID:     validTemplateID,
			},
		},
		{
			name: "missing template_id",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     "",
			},
		},
		{
			name: "invalid scheme",
			cfg: TerrakubeConfig{
				APIURL:         "ftp://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
			},
		},
		{
			name: "missing host",
			cfg: TerrakubeConfig{
				APIURL:         "https:///api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
			},
		},
		{
			name: "unparseable url",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid:badport",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
			},
		},
		{
			name: "invalid organization_id uuid",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: "not-a-uuid",
				TemplateID:     validTemplateID,
			},
		},
		{
			name: "non-canonical uppercase organization_id",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: strings.ToUpper(validOrgID),
				TemplateID:     validTemplateID,
			},
		},
		{
			name: "invalid template_id uuid",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     "not-a-uuid",
			},
		},
		{
			name: "non-canonical uppercase template_id",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     strings.ToUpper(validTemplateID),
			},
		},
		{
			name: "invalid dashboard_url scheme",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
				DashboardURL:   "ftp://dashboard.example.invalid",
			},
		},
		{
			name: "dashboard_url with query",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
				DashboardURL:   "https://dashboard.example.invalid/?foo=bar",
			},
		},
		{
			name: "dashboard_url with fragment",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
				DashboardURL:   "https://dashboard.example.invalid/#top",
			},
		},
		{
			name: "dashboard_url with userinfo",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
				DashboardURL:   "https://user:pass@dashboard.example.invalid",
			},
		},
		{
			name: "invalid plan_template_id uuid",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
				PlanTemplateID: "not-a-uuid",
			},
		},
		{
			name: "non-canonical uppercase plan_template_id",
			cfg: TerrakubeConfig{
				APIURL:         "https://terrakube.example.invalid/api/v1",
				OrganizationID: validOrgID,
				TemplateID:     validTemplateID,
				PlanTemplateID: strings.ToUpper(validPlanTemplateID),
			},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				catalog := makeCatalog(&tc.cfg)
				if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
					t.Fatalf("expected invalid terrakube config error, got %v", err)
				}
			},
		)
	}
}

func TestEnrollmentReleaseManifestValidation(t *testing.T) {
	enabled := true
	firstID := "11111111-1111-4000-8000-111111111111"
	secondID := "22222222-2222-4000-8000-222222222222"

	rawValid := `{"version":1,"apps":[{"name":"service","repository":"org/service","deployments":[` +
		`{"name":"service-qa","root":"opentofu/service/qa","workspace_id":"` + firstID +
		`","enabled":true,"shared_inputs":[],"depends_on":[],"release_manifest":"opentofu/service/qa/release.json","release_mode":"direct"},` +
		`{"name":"service-prod","root":"opentofu/service/prod","workspace_id":"` + secondID +
		`","enabled":true,"shared_inputs":[],"depends_on":[],"release_manifest":"opentofu/service/prod/manifests/release.json","release_mode":"pull-request"}` +
		`]}]}`

	var decoded registry
	issues, decodeErr := strictjson.UnmarshalStrict([]byte(rawValid), &decoded)
	if err := errors.Join(append(issues, decodeErr)...); err != nil {
		t.Fatalf("strict unmarshal valid release targets: %v", err)
	}

	entries, err := decoded.targets()
	if err != nil {
		t.Fatalf("valid release targets rejected: %v", err)
	}

	if len(entries) != 2 ||
		entries[0].ReleaseManifest != "opentofu/service/qa/release.json" ||
		entries[0].ReleaseMode != "direct" ||
		entries[1].ReleaseManifest != "opentofu/service/prod/manifests/release.json" ||
		entries[1].ReleaseMode != "pull-request" {
		t.Fatalf("decoded release targets = %+v", entries)
	}

	for _, tc := range []struct {
		name     string
		manifest string
		mode     string
	}{
		{
			name:     "manifest without mode",
			manifest: "opentofu/alpha/release.json",
			mode:     "",
		},
		{
			name:     "mode without manifest",
			manifest: "",
			mode:     "direct",
		},
		{
			name:     "unsupported release mode",
			manifest: "opentofu/alpha/release.json",
			mode:     "manual",
		},
		{
			name:     "manifest outside root",
			manifest: "opentofu/other/release.json",
			mode:     "direct",
		},
		{
			name:     "manifest sharing root prefix without slash",
			manifest: "opentofu/alpha-extra/release.json",
			mode:     "direct",
		},
		{
			name:     "manifest not ending in json",
			manifest: "opentofu/alpha/release.yaml",
			mode:     "pull-request",
		},
		{
			name:     "manifest with parent traversal",
			manifest: "opentofu/alpha/../alpha/release.json",
			mode:     "direct",
		},
		{
			name:     "manifest inside dotgit",
			manifest: "opentofu/alpha/.git/release.json",
			mode:     "direct",
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				catalog := registry{
					Version: 1,
					Apps: []application{
						{
							Name:       "alpha",
							Repository: "org/alpha",
							Deployments: []Target{
								{
									Name:            "alpha-qa",
									Root:            "opentofu/alpha",
									WorkspaceID:     firstID,
									Enabled:         &enabled,
									Shared:          []string{},
									DependsOn:       []string{},
									ReleaseManifest: tc.manifest,
									ReleaseMode:     tc.mode,
								},
							},
						},
					},
				}

				if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
					t.Fatalf("expected invalid enrollment error, got %v", err)
				}
			},
		)
	}
}

func TestRegistryValidatesDependsOnGraph(t *testing.T) {
	enabled := true
	alphaID := "11111111-1111-4000-8000-111111111111"
	betaID := "22222222-2222-4000-8000-222222222222"
	gammaID := "33333333-3333-4000-8000-333333333333"

	t.Run(
		"accepts acyclic dependency chain",
		func(t *testing.T) {
			catalog := registry{
				Version: 1,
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
							{
								Name:        "gamma",
								Root:        "opentofu/gamma",
								WorkspaceID: gammaID,
								Enabled:     &enabled,
								Shared:      []string{},
								DependsOn:   []string{"alpha", "beta"},
							},
						},
					},
				},
			}

			targets, err := catalog.targets()
			if err != nil {
				t.Fatalf("expected valid DAG, got %v", err)
			}

			if len(targets) != 3 {
				t.Fatalf("got %d targets, want 3", len(targets))
			}
		},
	)

	for _, tc := range []struct {
		name      string
		alphaDeps []string
		betaDeps  []string
		gammaDeps []string
	}{
		{
			name:     "unknown dependency",
			betaDeps: []string{"missing-workspace"},
		},
		{
			name:     "duplicate dependency",
			betaDeps: []string{"alpha", "alpha"},
		},
		{
			name:      "self dependency",
			alphaDeps: []string{"alpha"},
		},
		{
			name:      "two-node cycle",
			alphaDeps: []string{"beta"},
			betaDeps:  []string{"alpha"},
		},
		{
			name:      "three-node cycle",
			alphaDeps: []string{"gamma"},
			betaDeps:  []string{"alpha"},
			gammaDeps: []string{"beta"},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				catalog := registry{
					Version: 1,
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
									DependsOn:   nonNilSlice(tc.alphaDeps),
								},
								{
									Name:        "beta",
									Root:        "opentofu/beta",
									WorkspaceID: betaID,
									Enabled:     &enabled,
									Shared:      []string{},
									DependsOn:   nonNilSlice(tc.betaDeps),
								},
								{
									Name:        "gamma",
									Root:        "opentofu/gamma",
									WorkspaceID: gammaID,
									Enabled:     &enabled,
									Shared:      []string{},
									DependsOn:   nonNilSlice(tc.gammaDeps),
								},
							},
						},
					},
				}

				if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
					t.Fatalf("expected invalid enrollment error for %s, got %v", tc.name, err)
				}
			},
		)
	}

	t.Run(
		"requires depends_on on current enrollments but allows omitted depends_on in history",
		func(t *testing.T) {
			catalog := registry{
				Version: 1,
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
							},
						},
					},
				},
			}

			if _, err := catalog.targets(); !errors.Is(err, errRegistry) {
				t.Fatalf("expected missing depends_on to fail targets(), got %v", err)
			}

			if _, err := catalog.parseTargets(false); err != nil {
				t.Fatalf(
					"expected missing depends_on to pass historical parseTargets(false), got %v",
					err,
				)
			}
		},
	)
}
