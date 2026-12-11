package workspace

import (
	"bytes"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/cli"
)

func TestNewCmdHelpListsValidate(t *testing.T) {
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
		t.Fatalf("execute workspace --help: %v", err)
	}

	if !strings.Contains(out.String(), "validate") {
		t.Fatalf("expected validate in help output, got:\n%s", out.String())
	}
}

func TestValidateRejectsPositionalArgs(t *testing.T) {
	var out bytes.Buffer
	f := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := NewCmd(f)
	cmd.SetArgs([]string{"validate", "extra-arg"})

	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
}

func TestValidateCombinesEnvAndFlagMirrorsAndFailsOnBadInput(t *testing.T) {
	t.Setenv(
		validateMirrorsEnv,
		"registry.opentofu.org/agoodkind/opadmin=agoodkind/onepassword-admin",
	)

	mirrors, err := resolveMirrors(
		t.Context(),
		[]string{
			"registry.tf.infra.goodkind.io/goodkind/pveguest=agoodkind/terraform-provider-pveguest",
		},
	)
	if err != nil {
		t.Fatalf("resolveMirrors: %v", err)
	}

	if len(mirrors) != 2 {
		t.Fatalf("got %d mirrors, want 2", len(mirrors))
	}

	t.Setenv(validateMirrorsEnv, "invalid-mirror")
	if _, err := resolveMirrors(t.Context(), nil); err == nil {
		t.Fatal("expected error for invalid env mirror")
	}
}

func TestResolveGitHubTokenPrecedence(t *testing.T) {
	t.Setenv(primaryAuthEnv, "gh-tok")
	t.Setenv(fallbackAuthEnv, "github-tok")
	if got := resolveGitHubToken(); got != "gh-tok" {
		t.Fatalf("got %q, want gh-tok", got)
	}

	t.Setenv(primaryAuthEnv, "")
	if got := resolveGitHubToken(); got != "github-tok" {
		t.Fatalf("got %q, want github-tok", got)
	}
}
