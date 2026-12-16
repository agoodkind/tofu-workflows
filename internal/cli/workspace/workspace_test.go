package workspace

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agoodkind/tofu-workflows/internal/cli"
)

func TestNewCmdHelpListsValidateAndStyle(t *testing.T) {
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

	for _, want := range []string{"validate", "style"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("expected %s in help output, got:\n%s", want, out.String())
		}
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

func TestResolveValidateStyleAndBaseRef(t *testing.T) {
	f := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &bytes.Buffer{},
			Err: &bytes.Buffer{},
		},
	}

	cmd := newValidateCmd(f)

	t.Setenv(validateStyleEnv, "false")
	gotStyle, err := resolveStyleEnabled(cmd, true)
	if err != nil {
		t.Fatalf("resolveStyleEnabled: %v", err)
	}

	if gotStyle {
		t.Fatal("expected style to be false from env")
	}

	t.Setenv(validateStyleEnv, "not-a-bool")
	if _, err := resolveStyleEnabled(cmd, true); err == nil {
		t.Fatal("expected error for invalid TOFU_VALIDATE_STYLE")
	}

	t.Setenv(validateBaseRefEnv, "")
	t.Setenv(githubBaseRefEnv, "main")
	if got := resolveValidateBaseRef(cmd, ""); got != "origin/main" {
		t.Fatalf("got %q, want origin/main", got)
	}

	t.Setenv(validateBaseRefEnv, "upstream/main")
	if got := resolveValidateBaseRef(cmd, ""); got != "upstream/main" {
		t.Fatalf("got %q, want upstream/main", got)
	}
}

func TestStyleCmdRunsFullScan(t *testing.T) {
	root := t.TempDir()
	appDir := filepath.Join(root, "app")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(appDir, "main.tf"),
		[]byte("# This file defines staging locals.\nlocals {\n  x = var.a ? 1 : 2\n}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	f := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
		},
	}

	cmd := NewCmd(f)
	cmd.SetArgs([]string{"style", "--directory", root})

	err := cmd.ExecuteContext(t.Context())
	if err == nil {
		t.Fatal("expected style violation error")
	}

	if !strings.Contains(out.String(), "omit ternary conditional expressions") {
		t.Fatalf("unexpected style output:\n%s", out.String())
	}
}
