package terrakubequeue

import (
	"errors"
	"slices"
	"testing"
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
					},
					{
						Name:        "beta",
						Root:        "opentofu/beta",
						WorkspaceID: secondID,
						Enabled:     &enabled,
						Shared:      []string{},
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
