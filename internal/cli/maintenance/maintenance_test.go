package maintenance

import (
	"bytes"
	"context"
	"encoding/base64"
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

	t.Setenv(verifiedChangeEnv, "CHANGE")
	if err := perform(verify); err != nil || !canaryRan {
		t.Fatalf("canary: %v", err)
	}

	if err := perform(resume); err != nil || data != nil {
		t.Fatalf("resume: %v", err)
	}
}

func TestGenericInspection(t *testing.T) {
	safeUpdates := map[string][]string{
		"example_vm":       {"tags"},
		"example_download": {"*"},
	}

	for _, tc := range []struct {
		name, policy, resourceType, mode, actions, before, after, unknown string
		safe                                                              map[string][]string
		block                                                             bool
	}{
		{
			name:         "strict blocks create",
			policy:       policyStrict,
			resourceType: "example_secret",
			mode:         "managed",
			actions:      `["create"]`,
			after:        `{"name":"new"}`,
			block:        true,
		},
		{
			name:         "strict skips noop",
			policy:       policyStrict,
			resourceType: "example_secret",
			mode:         "managed",
			actions:      `["no-op"]`,
			before:       `{"name":"old"}`,
			after:        `{"name":"old"}`,
			block:        false,
		},
		{
			name:         "additive allows pure create",
			policy:       policyAdditive,
			resourceType: "example_secret",
			mode:         "managed",
			actions:      `["create"]`,
			after:        `{"name":"new"}`,
			block:        false,
		},
		{
			name:         "additive blocks update",
			policy:       policyAdditive,
			resourceType: "example_secret",
			mode:         "managed",
			actions:      `["update"]`,
			before:       `{"name":"old"}`,
			after:        `{"name":"new"}`,
			block:        true,
		},
		{
			name:         "additive blocks delete",
			policy:       policyAdditive,
			resourceType: "example_secret",
			mode:         "managed",
			actions:      `["delete"]`,
			before:       `{"name":"old"}`,
			block:        true,
		},
		{
			name:         "additive blocks replace",
			policy:       policyAdditive,
			resourceType: "example_secret",
			mode:         "managed",
			actions:      `["delete","create"]`,
			before:       `{"name":"old"}`,
			after:        `{"name":"new"}`,
			block:        true,
		},
		{
			name:         "safe updates allows listed attribute only",
			policy:       policyStrict,
			resourceType: "example_vm",
			mode:         "managed",
			actions:      `["update"]`,
			before:       `{"memory":8192,"tags":["a"]}`,
			after:        `{"memory":8192,"tags":["a","b"]}`,
			safe:         safeUpdates,
			block:        false,
		},
		{
			name:         "safe updates blocks unlisted attribute change",
			policy:       policyStrict,
			resourceType: "example_vm",
			mode:         "managed",
			actions:      `["update"]`,
			before:       `{"memory":8192,"tags":["a"]}`,
			after:        `{"memory":16384,"tags":["a","b"]}`,
			safe:         safeUpdates,
			block:        true,
		},
		{
			name:         "safe updates blocks unlisted unknown attribute",
			policy:       policyStrict,
			resourceType: "example_vm",
			mode:         "managed",
			actions:      `["update"]`,
			before:       `{"memory":8192,"tags":["a"]}`,
			after:        `{"memory":8192,"tags":["b"]}`,
			unknown:      `{"memory":true}`,
			safe:         safeUpdates,
			block:        true,
		},
		{
			name:         "safe updates wildcard allows in-place update",
			policy:       policyStrict,
			resourceType: "example_download",
			mode:         "managed",
			actions:      `["update"]`,
			before:       `{"url":"https://a.example/1"}`,
			after:        `{"url":"https://a.example/2"}`,
			safe:         safeUpdates,
			block:        false,
		},
		{
			name:         "safe updates wildcard still blocks replace",
			policy:       policyStrict,
			resourceType: "example_download",
			mode:         "managed",
			actions:      `["delete","create"]`,
			before:       `{"url":"https://a.example/1"}`,
			after:        `{"url":"https://a.example/2"}`,
			safe:         safeUpdates,
			block:        true,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				before := tc.before
				if before == "" {
					before = "null"
				}

				after := tc.after
				if after == "" {
					after = "null"
				}

				unknown := tc.unknown
				if unknown == "" {
					unknown = "{}"
				}

				planJSON := `{"format_version":"1.2","resource_changes":[{"mode":"` + tc.mode +
					`","type":"` + tc.resourceType + `","address":"` + tc.resourceType +
					`.target","change":{"actions":` + tc.actions + `,"before":` + before +
					`,"after":` + after + `,"after_unknown":` + unknown + `}}]}`

				for _, enforce := range []bool{false, true} {
					var out bytes.Buffer
					err := inspectGeneric(
						"core-ws",
						tc.policy,
						tc.safe,
						strings.NewReader(planJSON),
						&out,
						enforce,
					)
					if (err != nil && !errors.Is(err, errUnsafe)) ||
						errors.Is(err, errUnsafe) != (tc.block && enforce) ||
						strings.Contains(out.String(), "Maintenance required:") != tc.block {
						t.Fatalf(
							"inspectGeneric(enforce=%t) = %v, out=%q",
							enforce,
							err,
							out.String(),
						)
					}
				}
			},
		)
	}
}

func TestParseSafeUpdates(t *testing.T) {
	encode := func(raw string) string {
		return base64.StdEncoding.EncodeToString([]byte(raw))
	}

	if parsed, err := parseSafeUpdates(""); err != nil || parsed != nil {
		t.Fatalf("empty safe updates = %v, %v", parsed, err)
	}

	parsed, err := parseSafeUpdates(encode(`{"example_vm":["tags"],"example_dl":["*"]}`))
	if err != nil || len(parsed) != 2 {
		t.Fatalf("valid safe updates = %v, %v", parsed, err)
	}

	for _, bad := range []string{
		"not-base64!!!",
		encode(`{`),
		encode(`{"": ["tags"]}`),
		encode(`{"example_vm": []}`),
		encode(`{"example_vm": ["*", "tags"]}`),
		encode(`{"example_vm": [""]}`),
	} {
		if _, err := parseSafeUpdates(bad); !errors.Is(err, errInvalid) {
			t.Fatalf("parseSafeUpdates(%q) = %v, want errInvalid", bad, err)
		}
	}
}

func TestInspectCommandFlags(t *testing.T) {
	cmd := NewCmd()
	planJSON := `{"format_version":"1.2","resource_changes":[{"mode":"managed","type":"example_vm","address":"example_vm.main","change":{"actions":["update"],"before":{"memory":4096,"tags":["a"]},"after":{"memory":4096,"tags":["b"]}}}]}`
	encoded := base64.StdEncoding.EncodeToString([]byte(`{"example_vm":["tags"]}`))

	cmd.SetIn(strings.NewReader(planJSON))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{
		"inspect",
		"--workspace",
		"core-ws",
		"--policy",
		"strict",
		"--mode",
		"enforce",
		"--safe-updates",
		encoded,
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("inspect flag command failed: %v (out=%q)", err, out.String())
	}
}

func TestCriticalResourceGraphScope(t *testing.T) {
	baseConfig := `"configuration":{"root_module":{` +
		`"outputs":{"maintenance_critical_resources":{"expression":{"references":["module.vm"]}}},` +
		`"resources":[` +
		`{"address":"linux_file.vm_network","mode":"managed"},` +
		`{"address":"terraform_data.mail","mode":"managed"}` +
		`],` +
		`"module_calls":{` +
		`"vm":{"depends_on":["linux_file.vm_network"],"module":{"resources":[{"address":"example_vm.this","mode":"managed"}]}},` +
		`"base":{"depends_on":["module.vm"],"module":{"resources":[{"address":"example_file.motd","mode":"managed"}]}}` +
		`}}}`

	for _, tc := range []struct {
		name          string
		address       string
		actions       string
		outputChanges string
		block         bool
	}{
		{
			name:    "unrelated resource delete is allowed",
			address: "terraform_data.mail",
			actions: `["delete"]`,
			block:   false,
		},
		{
			name:    "downstream module replace is allowed",
			address: `module.base["infra-k3s-1"].example_file.motd`,
			actions: `["delete","create"]`,
			block:   false,
		},
		{
			name:    "critical module resource update is blocked",
			address: `module.vm["infra-k3s-1"].example_vm.this`,
			actions: `["update"]`,
			block:   true,
		},
		{
			name:    "transitive upstream dependency delete is blocked",
			address: "linux_file.vm_network",
			actions: `["delete"]`,
			block:   true,
		},
		{
			name:          "tampering with critical output is blocked",
			address:       "terraform_data.mail",
			actions:       `["no-op"]`,
			outputChanges: `,"output_changes":{"maintenance_critical_resources":{"actions":["update"]}}`,
			block:         true,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				rawAddr, err := json.Marshal(tc.address)
				if err != nil {
					t.Fatal(err)
				}

				planJSON := `{"format_version":"1.2",` + baseConfig + tc.outputChanges +
					`,"resource_changes":[{"mode":"managed","type":"example_res","address":` +
					string(rawAddr) + `,"change":{"actions":` + tc.actions + `}}]}`

				var out bytes.Buffer
				inspectErr := inspectGeneric(
					"vp6670-infra",
					policyStrict,
					nil,
					strings.NewReader(planJSON),
					&out,
					true,
				)
				if errors.Is(inspectErr, errUnsafe) != tc.block {
					t.Fatalf(
						"inspectGeneric() = %v (want block=%t), out=%q",
						inspectErr,
						tc.block,
						out.String(),
					)
				}
			},
		)
	}
}
