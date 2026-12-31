package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProtectedPlan(t *testing.T) {
	rules := []byte(`{"workspaces":{"vp6670-infra":"infrastructure"},"guests":{"131":"executors"}}`)

	for _, tc := range []struct {
		name, actions, after string
		block                bool
	}{
		{"resize", `["update"]`, `{"vm_id":131,"memory":[{"dedicated":16384}]}`, true},
		{"replace", `["delete","create"]`, `{"vm_id":131}`, true},
		{"tags", `["update"]`, `{"vm_id":131,"memory":[{"dedicated":8192}],"tags":["one"]}`, false},
		{"unknown", `["update"]`, `{"vm_id":131,"new_field":1}`, true},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				planJSON := `{"format_version":"1.2","resource_changes":[{"mode":"managed","type":"proxmox_virtual_environment_vm","address":"module.vm.server","change":{"actions":` + tc.actions + `,"before":{"vm_id":131,"memory":[{"dedicated":8192}]},"after":` + tc.after + `}}]}`

				for _, enforce := range []bool{false, true} {
					var out bytes.Buffer
					err := inspect(
						rules,
						"vp6670-infra",
						strings.NewReader(planJSON),
						&out,
						enforce,
					)
					if errors.Is(err, errUnsafe) != (tc.block && enforce) ||
						strings.Contains(out.String(), "VM 131") != tc.block {
						t.Fatalf("inspection returned %v, %s", err, out.String())
					}
				}
			},
		)
	}

	if !errors.Is(
		inspect(rules, "vp6670-infra", strings.NewReader("{}"), io.Discard, true),
		errInvalid,
	) {
		t.Fatal("accepted missing plan")
	}
}

func TestWorkspaceOwnership(t *testing.T) {
	rules := []byte(
		`{"workspaces":{"secrets-config":"workspace credentials","terrakube-service":"Terrakube and its database","terrakube-workspaces":"Terrakube scheduling"},"guests":{"131":"executors"}}`,
	)

	for _, tc := range []struct {
		name, workspace, resourceType, address string
		block                                  bool
	}{
		{
			name:         "ordinary role in protected workspace",
			workspace:    "secrets-config",
			resourceType: "vault_approle_auth_backend_role",
			address:      `vault_approle_auth_backend_role.workspace["cloudflare-waf-silver-flare"]`,
			block:        true,
		},
		{
			name:         "ordinary credentials",
			workspace:    "secrets-workspaces",
			resourceType: "vault_approle_auth_backend_role",
			address:      `vault_approle_auth_backend_role.workspace["cloudflare-waf-silver-flare"]`,
			block:        false,
		},
		{
			name:         "ordinary schedule",
			workspace:    "terrakube-deployments",
			resourceType: "terrakube_workspace_schedule",
			address:      "terrakube_workspace_schedule.broker_webhooks",
			block:        false,
		},
		{
			name:         "application VM",
			workspace:    "vp6670-guests",
			resourceType: "proxmox_virtual_environment_vm",
			address:      "module.vm.server",
			block:        false,
		},
		{
			name:         "protected secrets policy",
			workspace:    "secrets-config",
			resourceType: "vault_policy",
			address:      `vault_policy.workspace["terrakube-service"]`,
			block:        true,
		},
		{
			name:         "shared secrets mount",
			workspace:    "secrets-config",
			resourceType: "vault_mount",
			address:      "vault_mount.secret",
			block:        true,
		},
		{
			name:         "ordinary deployment in protected workspace",
			workspace:    "terrakube-workspaces",
			resourceType: "terrakube_workspace_vcs",
			address:      `terrakube_workspace_vcs.workspace["cloudflare-waf-silver-flare"]`,
			block:        true,
		},
		{
			name:         "protected terrakube workspace variable",
			workspace:    "terrakube-workspaces",
			resourceType: "terrakube_workspace_variable",
			address:      `terrakube_workspace_variable.vault_role_id["terrakube-service"]`,
			block:        true,
		},
		{
			name:         "shared organization variable",
			workspace:    "terrakube-workspaces",
			resourceType: "terrakube_organization_variable",
			address:      `terrakube_organization_variable.ephemeral_executor["EPHEMERAL_MEMORY_LIMIT"]`,
			block:        true,
		},
		{
			name:         "malformed index fails closed",
			workspace:    "terrakube-workspaces",
			resourceType: "terrakube_workspace_vcs",
			address:      "terrakube_workspace_vcs.workspace[0]",
			block:        true,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				rawAddress, err := json.Marshal(tc.address)
				if err != nil {
					t.Fatal(err)
				}

				planJSON := `{"format_version":"1.2","resource_changes":[{"mode":"managed","type":"` + tc.resourceType + `","address":` + string(
					rawAddress,
				) + `,"change":{"actions":["create"]}}]}`

				for _, enforce := range []bool{false, true} {
					var out bytes.Buffer
					inspectErr := inspect(
						rules,
						tc.workspace,
						strings.NewReader(planJSON),
						&out,
						enforce,
					)
					if (inspectErr != nil && !errors.Is(inspectErr, errUnsafe)) ||
						errors.Is(inspectErr, errUnsafe) != (tc.block && enforce) ||
						strings.Contains(out.String(), "Maintenance required:") != tc.block {
						t.Fatalf("inspection returned %v, %s", inspectErr, out.String())
					}
				}
			},
		)
	}
}

func TestDrainAndResume(t *testing.T) {
	for _, key := range []string{"OWNER", "CONTEXT", "CHANGE", "ORGANIZATION"} {
		t.Setenv("TERRAKUBE_MAINTENANCE_"+key, key)
	}

	path := filepath.Join(t.TempDir(), "record")
	var data map[string]string
	active := true
	var canaryRan bool
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		line := strings.Join(args, " ")
		switch {
		case name == "terrakube":
			if active && strings.Contains(line, "--status running") {
				return []byte(`[{"id":"3559"}]`), nil
			}

			return []byte("[]"), nil
		case strings.Contains(line, "get configmap"):
			return json.Marshal(map[string]map[string]string{
				"data":     data,
				"metadata": {"resourceVersion": "1"},
			})
		case strings.Contains(line, "patch configmap"):
			var patch struct {
				Data map[string]string `json:"data"`
			}
			if err := json.Unmarshal([]byte(args[len(args)-1]), &patch); err != nil {
				t.Fatal(err)
			}

			data = patch.Data
		case strings.Contains(line, "get jobs"):
			return []byte(`{"items":[]}`), nil
		case strings.Contains(line, "--dry-run=server"):
			return nil, &exec.ExitError{
				Stderr: []byte("exceeded quota for new Jobs during operator maintenance"),
			}
		case strings.Contains(line, "create job maintenance-canary"):
			canaryRan = true
		}

		return nil, nil
	}
	perform := func(verb operation) error {
		return operate(t.Context(), verb, path, io.Discard, run)
	}
	if err := perform(begin); err != nil || data["allowed"] != "3559" {
		t.Fatalf("drain: %v, %v", err, data)
	}

	if err := perform(begin); err != nil || data["phase"] != draining {
		t.Fatal("interrupted active apply")
	}

	active = false
	if err := perform(begin); err != nil || data["phase"] != paused {
		t.Fatalf("pause: %v, %v", err, data)
	}

	if perform(resume) == nil || perform(verify) == nil {
		t.Fatal("resumed without recovery evidence")
	}

	t.Setenv("TERRAKUBE_VERIFIED_CHANGE", "CHANGE")
	if err := perform(verify); err != nil || !canaryRan {
		t.Fatalf("canary: %v", err)
	}

	if err := perform(resume); err != nil || data != nil {
		t.Fatalf("resume: %v", err)
	}
}
