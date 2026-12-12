package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/cli"
	"github.com/agoodkind/tofu-workflows/internal/cli/root"
)

func executeRootHelp(t *testing.T, args ...string) string {
	t.Helper()

	var out bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := root.NewRoot(factory)
	cmd.SetArgs(args)

	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute %v: %v", args, err)
	}

	return out.String()
}

func TestRootHelpListsNouns(t *testing.T) {
	output := executeRootHelp(t, "--help")

	for _, noun := range []string{"queue", "release", "workspace"} {
		if !strings.Contains(output, noun) {
			t.Fatalf("expected noun %q in root help:\n%s", noun, output)
		}
	}
}

func TestReleaseHelpListsUpdate(t *testing.T) {
	output := executeRootHelp(t, "release", "--help")
	if !strings.Contains(output, "update") {
		t.Fatalf("expected verb %q in release help:\n%s", "update", output)
	}
}

func TestQueueHelpListsVerbs(t *testing.T) {
	output := executeRootHelp(t, "queue", "--help")

	for _, verb := range []string{"deploy", "matrix", "affected", "submit"} {
		if !strings.Contains(output, verb) {
			t.Fatalf("expected verb %q in queue help:\n%s", verb, output)
		}
	}
}

func TestWorkspaceHelpListsValidate(t *testing.T) {
	output := executeRootHelp(t, "workspace", "--help")
	if !strings.Contains(output, "validate") {
		t.Fatalf("expected verb %q in workspace help:\n%s", "validate", output)
	}
}
