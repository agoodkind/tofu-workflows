package maintenance

import (
	"encoding/json"
	"strings"
)

const (
	criticalResourcesOutput = "maintenance_critical_resources"
	minResourceSegments     = 2
	minDataResourceSegments = 3
)

type outputChange struct {
	Actions []string `json:"actions"`
}

type planConfiguration struct {
	RootModule *configModule `json:"root_module"`
}

type configModule struct {
	Outputs     map[string]configOutput     `json:"outputs"`
	Resources   []configResource            `json:"resources"`
	ModuleCalls map[string]configModuleCall `json:"module_calls"`
}

type configOutput struct {
	Expression json.RawMessage `json:"expression"`
}

type configResource struct {
	Address     string                     `json:"address"`
	Mode        string                     `json:"mode"`
	DependsOn   []string                   `json:"depends_on"`
	Expressions map[string]json.RawMessage `json:"expressions"`
}

type configModuleCall struct {
	DependsOn   []string                   `json:"depends_on"`
	Expressions map[string]json.RawMessage `json:"expressions"`
	Module      *configModule              `json:"module"`
}

type criticalScope struct {
	scoped    bool
	tampered  bool
	addresses map[string]bool
}

func resolveCriticalScope(proposed plan) criticalScope {
	if change, ok := proposed.OutputChanges[criticalResourcesOutput]; ok {
		action := strings.Join(change.Actions, ",")
		if action != "" && action != noOpAction && action != createAction {
			return criticalScope{tampered: true}
		}
	}

	if proposed.Configuration == nil || proposed.Configuration.RootModule == nil {
		return criticalScope{}
	}

	root := proposed.Configuration.RootModule
	out, ok := root.Outputs[criticalResourcesOutput]
	if !ok {
		return criticalScope{}
	}

	seeds := normalizeReferences("", collectReferences(out.Expression))
	if len(seeds) == 0 {
		return criticalScope{}
	}

	edges := map[string][]string{}
	indexModule("", root, edges)

	addresses := map[string]bool{}
	queue := append([]string(nil), seeds...)

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if addresses[current] {
			continue
		}

		addresses[current] = true
		for _, dep := range edges[current] {
			if !addresses[dep] {
				queue = append(queue, dep)
			}
		}
	}

	return criticalScope{
		scoped:    true,
		addresses: addresses,
	}
}

func (scope criticalScope) includes(address string) bool {
	if !scope.scoped {
		return true
	}

	return scope.addresses[stripResourceIndexes(address)]
}

func indexModule(prefix string, mod *configModule, edges map[string][]string) {
	if mod == nil {
		return
	}

	for _, res := range mod.Resources {
		addr := qualifyAddress(prefix, res.Address)
		if prefix != "" {
			edges[prefix] = append(edges[prefix], addr)
		}

		deps := normalizeReferences(prefix, res.DependsOn)
		for _, rawExpr := range res.Expressions {
			deps = append(deps, normalizeReferences(prefix, collectReferences(rawExpr))...)
		}

		edges[addr] = append(edges[addr], deps...)
	}

	for callName, call := range mod.ModuleCalls {
		callAddr := qualifyAddress(prefix, "module."+callName)
		if prefix != "" {
			edges[prefix] = append(edges[prefix], callAddr)
		}

		deps := normalizeReferences(prefix, call.DependsOn)
		for _, rawExpr := range call.Expressions {
			deps = append(deps, normalizeReferences(prefix, collectReferences(rawExpr))...)
		}

		edges[callAddr] = append(edges[callAddr], deps...)
		indexModule(callAddr, call.Module, edges)
	}
}

func collectReferences(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}

	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		var refs []string

		for key, val := range obj {
			if key == "references" {
				var list []string
				if json.Unmarshal(val, &list) == nil {
					refs = append(refs, list...)
				}

				continue
			}

			refs = append(refs, collectReferences(val)...)
		}

		return refs
	}

	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil {
		var refs []string

		for _, elem := range arr {
			refs = append(refs, collectReferences(elem)...)
		}

		return refs
	}

	return nil
}

func normalizeReferences(prefix string, refs []string) []string {
	ignoredRoots := map[string]bool{
		"var":       true,
		"local":     true,
		"each":      true,
		"count":     true,
		"path":      true,
		"terraform": true,
		"self":      true,
	}
	var result []string

	for _, raw := range refs {
		cleaned := stripResourceIndexes(strings.TrimSpace(raw))
		if cleaned == "" {
			continue
		}

		parts := strings.Split(cleaned, ".")
		if ignoredRoots[parts[0]] {
			continue
		}

		switch parts[0] {
		case "module":
			if len(parts) >= minResourceSegments {
				result = append(result, qualifyAddress(prefix, parts[0]+"."+parts[1]))
			}
		case dataMode:
			if len(parts) >= minDataResourceSegments {
				result = append(result, qualifyAddress(prefix, parts[0]+"."+parts[1]+"."+parts[2]))
			}
		default:
			if len(parts) >= minResourceSegments {
				result = append(result, qualifyAddress(prefix, parts[0]+"."+parts[1]))
			}
		}
	}

	return result
}

func qualifyAddress(prefix, addr string) string {
	if prefix == "" {
		return addr
	}

	return prefix + "." + addr
}

func stripResourceIndexes(address string) string {
	var builder strings.Builder
	builder.Grow(len(address))

	depth := 0
	inQuote := false
	escaped := false

	for i := range len(address) {
		byteChar := address[i]
		if depth == 0 {
			if byteChar == '[' {
				depth = 1
			} else {
				builder.WriteByte(byteChar)
			}

			continue
		}

		depth, inQuote, escaped = stepIndexBracket(byteChar, depth, inQuote, escaped)
	}

	return builder.String()
}

func stepIndexBracket(byteChar byte, depth int, inQuote, escaped bool) (int, bool, bool) {
	if escaped {
		return depth, inQuote, false
	}

	if inQuote {
		switch byteChar {
		case '\\':
			return depth, true, true
		case '"':
			return depth, false, false
		default:
			return depth, true, false
		}
	}

	switch byteChar {
	case '"':
		return depth, true, false
	case '[':
		return depth + 1, false, false
	case ']':
		return depth - 1, false, false
	default:
		return depth, false, false
	}
}
