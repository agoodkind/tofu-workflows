package terrakubequeue

import (
	"regexp"
	"strings"
)

// Match whole values so quoted arrows stay inside strings.
const (
	openTofuActions  = "OpenTofu will perform the following actions:"
	terraformActions = "Terraform will perform the following actions:"
	planOutputs      = "Changes to Outputs:"
	planQuotedString = `"(?:[^"\\]|\\.)*"`
	planField        = `(?:[\w.-]+|` + planQuotedString + `)[ \t]+=[ \t]+`
	planScalar       = `(?:` + planQuotedString + `|true|false|null|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?` +
		`|\((?:sensitive value|known after apply)\))`
)

var (
	planContent = regexp.MustCompile(`^(?:$|[ \t]|(?:[+-](?:/[+-])?|~|<=) )`)
	planSign    = regexp.MustCompile(`^([ \t]+)([+-])((?:/[+-])?(?:[ \t].*|$))`)
	planUpdate  = regexp.MustCompile(
		`^([ \t]*)~([ \t]+(?:` + planField + `)?)(` + planScalar + `) -> (` + planScalar + `)(,?)([ \t]+#.*)?$`,
	)
	unchangedField = regexp.MustCompile(`^[ \t]+` + planField + planScalar + `$`)
	hiddenFields   = regexp.MustCompile(`^[ \t]+# \(\d+ unchanged .* hidden\)$`)
)

// Totals and diagnostics end each section of indented changes.
func planChanges(output string) string {
	var changes []string

	inSection := false

	for line := range strings.SplitSeq(output, "\n") {
		switch line {
		case openTofuActions, terraformActions:
			inSection = true
		case planOutputs:
			inSection = true

			changes = append(changes, line)
		default:
			if !planContent.MatchString(line) {
				inSection = false
			}

			if inSection {
				changes = append(changes, line)
			}
		}
	}

	return formatPlanDiff(strings.Trim(strings.Join(changes, "\n"), "\n"))
}

func formatPlanDiff(output string) string {
	var lines []string

	updating := false

	for line := range strings.SplitSeq(output, "\n") {
		switch {
		case strings.HasPrefix(line, "  ~ resource "):
			updating = true
		case line == "    }":
			updating = false
		case hiddenFields.MatchString(line), updating && unchangedField.MatchString(line):
			continue
		}

		lines = append(lines, formatChangeLine(line))
	}

	return strings.Join(lines, "\n")
}

func formatChangeLine(line string) string {
	if strings.HasPrefix(strings.TrimLeft(line, " \t"), "~") {
		return planUpdate.ReplaceAllString(line, "-$1$2$3$5\n+$1$2$4$5$6")
	}

	return planSign.ReplaceAllString(line, "$2$1$3")
}
