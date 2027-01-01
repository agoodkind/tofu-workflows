package terrakubequeue

import (
	"context"
	"fmt"
	"path"
	"strings"
)

const minQuotedYAMLLength = 2

func (rule dependencyRule) validYAMLFieldRequiresRule(knownTargets map[string]bool) bool {
	if !validRepoPath(rule.File) || rule.Field == "" ||
		strings.TrimSpace(rule.Field) != rule.Field ||
		len(rule.Values) == 0 {
		return false
	}

	if len(rule.Requires) > 0 || rule.Glob != "" || rule.StripSuffix != "" ||
		rule.TargetRootPrefix != "" || rule.HCLLocalAttribute != "" ||
		rule.ModulePrefix != "" || rule.RequireMapped || len(rule.Modules) > 0 ||
		len(rule.Providers) > 0 {
		return false
	}

	for key, required := range rule.Values {
		if key == "" || strings.TrimSpace(key) != key || required == nil ||
			!validWorkspaceNames(required, knownTargets, true) {
			return false
		}
	}

	if rule.DefaultValue != "" {
		if _, ok := rule.Values[rule.DefaultValue]; !ok {
			return false
		}
	}

	return true
}

func (evaluator *dependencyRuleEvaluator) evaluateYAMLFieldRequiresRule(
	ctx context.Context,
	target Target,
	rule dependencyRule,
	derived map[string]string,
) ([]string, error) {
	relPath := path.Join(target.Root, rule.File)

	data, found, err := evaluator.source.readFile(ctx, relPath)
	if err != nil || !found {
		return nil, err
	}

	value, ok := readYAMLTopLevelStringField(data, rule.Field)
	if !ok {
		if rule.DefaultValue == "" {
			return []string{
				fmt.Sprintf("%s is missing a non-empty string %q field", relPath, rule.Field),
			}, nil
		}

		value = rule.DefaultValue
	}

	required, mapped := rule.Values[value]
	if !mapped {
		return []string{
			fmt.Sprintf(
				"workspace %s has unmapped %s value %q in %s",
				target.Name,
				rule.Field,
				value,
				relPath,
			),
		}, nil
	}

	recordDerived(derived, required, relPath)

	return nil, nil
}

func readYAMLTopLevelStringField(data []byte, field string) (string, bool) {
	prefix := field + ":"

	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") ||
			strings.HasPrefix(line, "#") {
			continue
		}

		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			continue
		}

		raw := strings.TrimSpace(rest)
		if raw == "" || strings.HasPrefix(raw, "#") {
			return "", false
		}

		if len(raw) >= minQuotedYAMLLength && (raw[0] == '"' || raw[0] == '\'') {
			quote := raw[0]
			end := strings.IndexByte(raw[1:], quote)
			if end < 0 {
				return "", false
			}

			trimmed := strings.TrimSpace(raw[1 : 1+end])
			if trimmed == "" {
				return "", false
			}

			return trimmed, true
		}

		if idx := strings.Index(raw, " #"); idx >= 0 {
			raw = raw[:idx]
		}

		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return "", false
		}

		return trimmed, true
	}

	return "", false
}
