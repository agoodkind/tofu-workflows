package terrakubetargets

import (
	"bytes"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const catalogFixture = `{
	"version": 1,
	"apps": [
		{"name":"shop","repository":"example-fixture-owner/shop","release":{"adapter":"shop"},"deployments":[
			{"name":"qa","root":"opentofu/shop/qa","environment":"terrakube-qa","enabled":true},
			{"name":"prod","root":"opentofu/shop/prod","environment":"terrakube-prod","enabled":false,
			 "promotion_branch":"terrakube/prod","shared_inputs":[]}
		]},
		{"name":"example","repository":"example-fixture-owner/example","deployments":[
			{"name":"demo","root":"opentofu/example/demo","environment":"terrakube-demo","enabled":true}
		]},
		{"name":"paused","repository":"example-fixture-owner/paused","deployments":[
			{"name":"paused","root":"opentofu/paused/test","environment":"terrakube-paused","enabled":false}
		]}
	]
}`

const (
	qaOutput   = `{"name":"qa","root":"opentofu/shop/qa","environment":"terrakube-qa","workspace":"qa-deploy"}`
	demoOutput = `{"name":"demo","root":"opentofu/example/demo","environment":"terrakube-demo","workspace":"demo-deploy"}`
)

func TestCommandSelectsTargets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		args           []string
		standardOutput string
		actionsOutput  string
	}{
		{name: "all enabled", standardOutput: "[" + qaOutput + "," + demoOutput + "]\n"},
		{
			name:           "empty repository selects all",
			args:           []string{"--repository="},
			standardOutput: "[" + qaOutput + "," + demoOutput + "]\n",
		},

		{
			name:           "repository",
			args:           []string{"--repository", "EXAMPLE-FIXTURE-OWNER/SHOP"},
			standardOutput: "[" + qaOutput + "]\n",
		},
		{
			name:           "disabled app",
			args:           []string{"--repository", "example-fixture-owner/paused"},
			standardOutput: "[]\n",
		},
		{
			name: "GitHub output",
			args: []string{
				"--repository",
				"example-fixture-owner/shop",
				"--github-output",
			},
			actionsOutput: "[" + qaOutput + "]",
		},
	}

	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				t.Parallel()

				var stdout bytes.Buffer
				var actionsOutput string
				command := newCommand(
					func(filename string) ([]byte, error) {
						if filename != filepath.Join(
							"fixture-checkout",
							".github",
							"terrakube",
							"enrollments.json",
						) {
							t.Fatalf("read unexpected file %q", filename)
						}

						return []byte(catalogFixture), nil
					},
					func(key, value string) error {
						if key != "targets" {
							t.Fatalf("write unexpected output %q", key)
						}

						actionsOutput = value

						return nil
					},
				)
				command.SetOut(&stdout)
				command.SetArgs(append([]string{"fixture-checkout"}, test.args...))

				if err := command.Execute(); err != nil {
					t.Fatal(err)
				}

				if stdout.String() != test.standardOutput {
					t.Errorf("stdout = %q, want %q", stdout.String(), test.standardOutput)
				}

				if actionsOutput != test.actionsOutput {
					t.Errorf("GitHub output = %q, want %q", actionsOutput, test.actionsOutput)
				}
			},
		)
	}
}

func TestCommandRejectsInvalidCatalogOrRepository(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    string
		readErr error
		args    []string
		want    string
	}{
		{name: "missing catalog", readErr: fs.ErrNotExist, want: "read deployment catalog"},
		{name: "malformed JSON", data: "{", want: "decode deployment catalog"},
		{
			name: "unsupported version",
			data: strings.Replace(catalogFixture, `"version": 1`, `"version": 2`, 1),
			want: "unsupported version 2",
		},
		{
			name: "missing enabled",
			data: strings.Replace(catalogFixture, `,"enabled":true`, "", 1),
			want: "requires a boolean enabled value",
		},
		{
			name: "duplicate JSON key",
			data: strings.Replace(
				catalogFixture,
				`"enabled":true`,
				`"enabled":true,"enabled":false`,
				1,
			),
			want: "duplicate field",
		},
		{
			name: "duplicate name outside filter",
			data: strings.Replace(catalogFixture, `"name":"demo"`, `"name":"qa"`, 1),
			args: []string{"--repository", "example-fixture-owner/shop"},
			want: "duplicate deployment name",
		},
		{
			name: "overlapping root",
			data: strings.Replace(
				catalogFixture,
				"opentofu/example/demo",
				"opentofu/shop/qa/demo",
				1,
			),
			want: "overlap",
		},
		{
			name: "duplicate environment",
			data: strings.Replace(catalogFixture, "terrakube-demo", "terrakube-qa", 1),
			want: "duplicate deployment environment",
		},
		{
			name: "duplicate repository",
			data: strings.Replace(
				catalogFixture,
				"example-fixture-owner/example",
				"Example-Fixture-Owner/Shop",
				1,
			),
			want: "duplicate app repository",
		},
		{
			name: "unknown repository",
			data: catalogFixture,
			args: []string{"--repository", "example-fixture-owner/missing"},
			want: "does not have an app",
		},
		{
			name: "invalid repository",
			data: catalogFixture,
			args: []string{"--repository", "example-fixture-owner/.."},
			want: "GitHub owner/repo",
		},
	}

	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				t.Parallel()

				var stdout bytes.Buffer
				command := newCommand(
					func(string) ([]byte, error) { return []byte(test.data), test.readErr },
					func(string, string) error {
						t.Fatal("wrote GitHub output for invalid input")

						return nil
					},
				)
				command.SetOut(&stdout)
				command.SetArgs(
					append([]string{"fixture-checkout", "--github-output"}, test.args...),
				)

				err := command.Execute()
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Errorf("error = %v, want %q", err, test.want)
				}

				if stdout.Len() != 0 {
					t.Errorf("wrote stdout for invalid input: %q", stdout.String())
				}
			},
		)
	}
}

func TestCommandReportsGitHubOutputWriteError(t *testing.T) {
	t.Setenv(githubOutputVariable, t.TempDir())

	command := newCommand(
		func(string) ([]byte, error) { return []byte(catalogFixture), nil },
		setGitHubOutput,
	)
	command.SetArgs([]string{"fixture-checkout", "--github-output"})

	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "write GITHUB_OUTPUT") {
		t.Fatalf("error = %v, want GitHub output write error", err)
	}
}
