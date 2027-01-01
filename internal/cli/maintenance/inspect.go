// Package maintenance identifies changes that could interrupt Terrakube.
package maintenance

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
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
	Format        string                  `json:"format_version"`
	Errored       bool                    `json:"errored"`
	Resources     []resource              `json:"resource_changes"`
	Planned       json.RawMessage         `json:"planned_values"`
	OutputChanges map[string]outputChange `json:"output_changes"`
	Configuration *planConfiguration      `json:"configuration"`
}

const (
	dataMode     = "data"
	noOpAction   = "no-op"
	createAction = "create"
	updateAction = "update"
)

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

	return inspectPlan(
		workspace,
		input,
		output,
		enforce,
		func(item resource) string { return item.risk(role, rules.Guests) },
	)
}

func inspectGeneric(
	workspace string,
	policyMode string,
	safeUpdates map[string][]string,
	input io.Reader,
	output io.Writer,
	enforce bool,
) error {
	if workspace == "" || (policyMode != policyStrict && policyMode != policyAdditive) {
		return errInvalid
	}

	proposed, err := parsePlan(input)
	if err != nil {
		return err
	}

	scope := resolveCriticalScope(proposed)
	blocked := false
	if scope.tampered {
		blocked = true
		fmt.Fprintf(
			output,
			"Maintenance required: output.%s in %s. "+
				"Changing the critical resource declaration requires operator maintenance before applying.\n",
			criticalResourcesOutput,
			workspace,
		)
	}

	for _, item := range proposed.Resources {
		if item.Mode == dataMode || strings.Join(item.Change.Actions, ",") == noOpAction {
			continue
		}

		if !scope.includes(item.Address) {
			continue
		}

		reason := item.genericRisk(policyMode, safeUpdates)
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

func inspectPlan(
	workspace string,
	input io.Reader,
	output io.Writer,
	enforce bool,
	classify func(resource) string,
) error {
	proposed, err := parsePlan(input)
	if err != nil {
		return err
	}

	blocked := false

	for _, item := range proposed.Resources {
		if item.Mode == dataMode || strings.Join(item.Change.Actions, ",") == noOpAction {
			continue
		}

		reason := classify(item)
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

func parsePlan(input io.Reader) (plan, error) {
	var proposed plan
	decoder := json.NewDecoder(input)
	decoder.UseNumber()
	if decoder.Decode(&proposed) != nil || !strings.HasPrefix(proposed.Format, "1.") ||
		proposed.Errored ||
		decoder.Decode(new(json.RawMessage)) != io.EOF ||
		(proposed.Resources == nil && proposed.Planned == nil) {
		return plan{}, errInvalid
	}

	return proposed, nil
}

func parseSafeUpdates(encoded string) (map[string][]string, error) {
	if encoded == "" {
		return nil, nil
	}

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errInvalid
	}

	var parsed map[string][]string
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if decoder.Decode(&parsed) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errInvalid
	}

	for resourceType, attrs := range parsed {
		if strings.TrimSpace(resourceType) == "" || len(attrs) == 0 {
			return nil, errInvalid
		}

		hasWildcard := slices.Contains(attrs, "*")
		if hasWildcard && len(attrs) > 1 {
			return nil, errInvalid
		}

		for _, attr := range attrs {
			if strings.TrimSpace(attr) == "" {
				return nil, errInvalid
			}
		}
	}

	return parsed, nil
}

func (item resource) genericRisk(policyMode string, safeUpdates map[string][]string) string {
	action := strings.Join(item.Change.Actions, ",")
	if policyMode == policyAdditive && action == createAction {
		return ""
	}

	if action == updateAction {
		if allowed, ok := safeUpdates[item.Type]; ok && allowedUpdate(item, allowed) {
			return ""
		}
	}

	return fmt.Sprintf("The %s operation requires operator maintenance before applying.", action)
}

func allowedUpdate(item resource, allowed []string) bool {
	if len(allowed) == 1 && allowed[0] == "*" {
		return true
	}

	change := item.Change
	if len(change.Before) == 0 || len(change.After) == 0 {
		return false
	}

	allowedSet := make(map[string]bool, len(allowed))
	for _, attr := range allowed {
		allowedSet[attr] = true
	}

	for key, value := range change.Unknown {
		if !allowedSet[key] && string(value) != "false" {
			return false
		}
	}

	for key, beforeVal := range change.Before {
		if allowedSet[key] {
			continue
		}

		afterVal, exists := change.After[key]
		if !exists || !reflect.DeepEqual(beforeVal, afterVal) {
			return false
		}
	}

	for key := range change.After {
		if !allowedSet[key] {
			if _, exists := change.Before[key]; !exists {
				return false
			}
		}
	}

	return true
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
