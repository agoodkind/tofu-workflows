package queue

import (
	"bytes"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/cli"
)

func TestNewCmdHelpListsQueueVerbs(t *testing.T) {
	var out bytes.Buffer
	f := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := NewCmd(f)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute queue --help: %v", err)
	}

	output := out.String()

	for _, verb := range []string{"deploy", "matrix", "affected", "submit", "plan"} {
		if !strings.Contains(output, verb) {
			t.Fatalf("expected verb %q in help output:\n%s", verb, output)
		}
	}
}
