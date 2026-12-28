package terrakubequeue

import (
	"strings"
	"testing"
)

func TestPlanChangesIsolatesResourceFields(t *testing.T) {
	input := `Plan: 0 to add, 1 to change, 0 to destroy.
Warning: Incomplete lock file information
  - example/provider
OpenTofu used the selected providers to generate the following execution
plan. Resource actions are indicated with the following symbols:
  ~ update in-place (current -> planned)

OpenTofu will perform the following actions:

  # module.access.realm.example will be updated in-place
  ~ resource "realm" "example" {
      ~ default = false -> true
        id      = "unchanged"
      ~ tags    = {
          ~ "route" = "a -> b" -> "c -> d"
        }
      ~ email = (sensitive value)
        # (8 unchanged attributes hidden)
    }

Plan: 0 to add, 1 to change, 0 to destroy.

Changes to Outputs:
  ~ version = 1 -> (known after apply)

Warning: Deprecated Resource
  on main.tf line 23`

	want := `  # module.access.realm.example will be updated in-place
  ~ resource "realm" "example" {
-       default = false
+       default = true
      ~ tags    = {
-           "route" = "a -> b"
+           "route" = "c -> d"
        }
      ~ email = (sensitive value)
    }

Changes to Outputs:
-   version = 1
+   version = (known after apply)`

	if got := planChanges(input); got != want {
		t.Fatalf("plan diff:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlanChangesPreservesImportAndReplacement(t *testing.T) {
	input := `Terraform will perform the following actions:

  # example.first will be imported
    resource "example" "first" {
        id = "first"
    }

  # example.second must be replaced
-/+ resource "example" "second" {
      ~ size = 1 -> 2 # forces replacement
      ~ tags = [
          - "old",
          + "new",
          ~ "a" -> "b",
        ]
    }

Plan: 1 to import, 1 to add, 0 to change, 1 to destroy.`

	diff := planChanges(input)

	for _, want := range []string{
		"example.first will be imported",
		`id = "first"`,
		"example.second must be replaced",
		"-/+ resource",
		"-       size = 1\n+       size = 2 # forces replacement",
		`-           "old",`,
		`+           "new",`,
		`-           "a",`,
		`+           "b",`,
	} {
		if !strings.Contains(diff, want) {
			t.Fatalf("plan diff lacks %q:\n%s", want, diff)
		}
	}
}

func TestPlanChangesRequiresActionSection(t *testing.T) {
	input := "Warning: Deprecated Resource\n  - example\nPlan: 1 to add, 0 to change, 0 to destroy."
	if got := planChanges(input); got != "" {
		t.Fatalf("plan summary produced a diff: %q", got)
	}
}
