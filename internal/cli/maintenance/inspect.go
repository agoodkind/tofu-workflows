// Package maintenance identifies changes that could interrupt Terrakube.
package maintenance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
)

type policy struct {
	Workspaces map[string]string `json:"workspaces"`
	Guests     map[string]string `json:"guests"`
}

type resource struct {
	Address string `json:"address"`
	Type    string `json:"type"`
	Mode    string `json:"mode"`
	Change  struct {
		Actions []string                   `json:"actions"`
		Before  map[string]json.RawMessage `json:"before"`
		After   map[string]json.RawMessage `json:"after"`
		Unknown map[string]json.RawMessage `json:"after_unknown"`
	} `json:"change"`
}

type plan struct {
	Format    string          `json:"format_version"`
	Errored   bool            `json:"errored"`
	Resources []resource      `json:"resource_changes"`
	Planned   json.RawMessage `json:"planned_values"`
}

const updateAction = "update"

var (
	errUnsafe  = errors.New("complete maintenance outside Terrakube before applying this change")
	errInvalid = errors.New("provide a valid OpenTofu plan and maintenance policy")
)

func inspect(raw []byte, workspace string, input io.Reader, output io.Writer, enforce bool) error {
	var rules policy
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&rules) != nil || len(rules.Workspaces) == 0 || len(rules.Guests) == 0 ||
		workspace == "" {
		return errInvalid
	}

	role, protected := rules.Workspaces[workspace]
	if !protected {
		if _, err := io.Copy(io.Discard, input); err != nil {
			return errInvalid
		}

		return nil
	}

	var proposed plan
	decoder = json.NewDecoder(input)
	decoder.UseNumber()
	if decoder.Decode(&proposed) != nil || !strings.HasPrefix(proposed.Format, "1.") ||
		proposed.Errored ||
		decoder.Decode(new(json.RawMessage)) != io.EOF ||
		(proposed.Resources == nil && proposed.Planned == nil) {
		return errInvalid
	}

	blocked := false

	for _, item := range proposed.Resources {
		if item.Mode == "data" || strings.Join(item.Change.Actions, ",") == "no-op" {
			continue
		}

		if target, ok := scopedWorkspaceTarget(workspace, item.Address); ok {
			if _, targetProtected := rules.Workspaces[target]; !targetProtected {
				continue
			}
		}

		reason := item.risk(role, rules.Guests)
		if reason == "" {
			continue
		}

		blocked = true
		fmt.Fprintf(output, "Maintenance required: %s in %s. %s\n", item.Address, workspace, reason)
	}

	if blocked {
		fmt.Fprintln(
			output,
			"Run tofu-workflows maintenance begin from the operator machine. Wait for active runs to finish. "+
				"Apply the reviewed change outside Terrakube. Run tofu-workflows maintenance verify before resume.",
		)
		if enforce {
			return errUnsafe
		}
	}

	return nil
}

func scopedWorkspaceTarget(workspace, address string) (string, bool) {
	scopedPrefixes := map[string][]string{
		"secrets-config": {
			"vault_policy.workspace[",
			"vault_approle_auth_backend_role.workspace[",
			"vault_approle_auth_backend_role_secret_id.workspace[",
			"vault_kv_secret_v2.workspace_approle[",
		},
		"terrakube-workspaces": {
			"terrakube_workspace_vcs.workspace[",
			"terrakube_workspace_variable.vault_addr[",
			"terrakube_workspace_variable.vault_role_id[",
			"terrakube_workspace_variable.vault_secret_id[",
		},
	}

	for _, prefix := range scopedPrefixes[workspace] {
		rest, ok := strings.CutPrefix(address, prefix)
		if !ok || !strings.HasSuffix(rest, "]") {
			continue
		}

		target, err := strconv.Unquote(strings.TrimSuffix(rest, "]"))
		if err == nil && target != "" {
			return target, true
		}
	}

	return "", false
}

func (item resource) risk(role string, guests map[string]string) string {
	change := item.Change
	action := strings.Join(change.Actions, ",")
	if item.Type == "proxmox_virtual_environment_vm" {
		return item.guestRisk(action, guests)
	}

	if action == updateAction && item.Type == "pveguest_download" {
		return ""
	}

	return fmt.Sprintf(
		"The %s operation can affect %s. Verify service availability before resuming.",
		action,
		role,
	)
}

func (item resource) guestRisk(action string, guests map[string]string) string {
	change := item.Change
	vmID := strings.Trim(string(change.Before["vm_id"]), "\"")
	if vmID == "" {
		vmID = strings.Trim(string(change.After["vm_id"]), "\"")
	}

	name, ok := guests[vmID]
	if !ok {
		return "Verify the VM identity and its role before applying this change."
	}

	if action == updateAction && tagsOnly(item) {
		return ""
	}

	target := fmt.Sprintf("VM %s runs %s. ", vmID, name)
	if action == updateAction && !bytes.Equal(change.Before["memory"], change.After["memory"]) {
		return target + "Changing memory can restart this VM. Verify the new memory in Proxmox. " +
			"Wait for Kubernetes to report Ready."
	}

	return target + "Check power, placement and network settings in Proxmox before resuming."
}

func tagsOnly(item resource) bool {
	change := item.Change
	if len(change.Before) == 0 || len(change.After) == 0 {
		return false
	}

	for key, value := range change.Unknown {
		if key != "tags" && string(value) != "false" {
			return false
		}
	}

	delete(change.Before, "tags")
	delete(change.After, "tags")

	return reflect.DeepEqual(change.Before, change.After)
}
