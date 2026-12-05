package terrakubeexec

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

const (
	referenceCommit = "1234567890123456789012345678901234567890"
	qaTokenName     = "OP_SERVICE_ACCOUNT_TOKEN_TACK_QA"
	fakeToken       = "synthetic-resolver-token"
	fakeValue       = "synthetic-field-value"
	referencesQA    = `{
		"version":1,
		"service":"tack",
		"deployment":"tack-qa",
		"vault":"tack-qa",
		"service_account_env":"OP_SERVICE_ACCOUNT_TOKEN_TACK_QA",
		"references":{
			"AWS_ACCESS_KEY_ID":"op://tack-qa/state/access-key-id",
			"AWS_SECRET_ACCESS_KEY":"op://tack-qa/state/secret-access-key",
			"CONFIGS_DEPLOY_PROVIDER_TOKEN":"op://tack-qa/providers/read-token",
			"CONFIGS_DEPLOY_SSH_PRIVATE_KEY":"op://tack-qa/deployment-ssh/private-key",
			"CONFIGS_DEPLOY_SSH_KNOWN_HOSTS":"op://tack-qa/deployment-ssh/known-hosts",
			"TF_VAR_vault_tack_qa_app_password":"op://tack-qa/opentofu/app-password",
			"TF_VAR_vault_tofu_state_passphrase":"op://tack-qa/state/encryption-passphrase"
		}
	}`

	testSecretProdTokenName           = "OP_SERVICE_ACCOUNT_TOKEN_TACK_PROD"
	testSecretUnrelatedConnectToken   = "OP_CONNECT_TOKEN=synthetic-unrelated-token"
	testSecretUnrelatedTofuValue      = "TF_VAR_unrelated=synthetic-unrelated-value"
	testSecretHomeAssignment          = "HOME=/private/home"
	testSecretPathAssignment          = "PATH=/usr/local/bin:/usr/bin:/bin"
	testSecretCacheAssignment         = "OP_CACHE=false"
	testSecretGenericTokenName        = "OP_SERVICE_ACCOUNT_TOKEN"
	testSecretCLIPath                 = "/usr/local/bin/op"
	testSecretReadCommand             = "read"
	testSecretReadFlag                = "--no-newline"
	testSecretReadArgumentCount       = 3
	testSecretExpectedFieldCount      = 7
	testSecretQAPrefix                = "op://tack-qa/"
	testSecretProdPrefix              = "op://tack-prod/"
	testSecretRoot                    = "/private"
	testSecretService                 = "tack"
	testSecretQADeployment            = "tack-qa"
	testSecretProdDeployment          = "tack-prod"
	testSecretAgentSocket             = "/private/agent.sock"
	testSecretSocketAssignment        = "SSH_AUTH_SOCK=/private/agent.sock"
	testSecretAutomationAssignment    = "TF_IN_AUTOMATION=1"
	testSecretAWSAccessKeyVariable    = "AWS_ACCESS_KEY_ID"
	testSecretAWSSecretKeyVariable    = "AWS_SECRET_ACCESS_KEY"
	testSecretAppPasswordVariable     = "TF_VAR_vault_tack_qa_app_password"
	testSecretStatePassphraseVariable = "TF_VAR_vault_tofu_state_passphrase"
	testSecretEnvironmentVariable     = "CONFIGSCTL_TOFU_SECRET_ENVIRONMENT"
	testSecretEnvironmentInputs       = "=AWS_ACCESS_KEY_ID,AWS_SECRET_ACCESS_KEY,TF_VAR_vault_tack_qa_app_password,TF_VAR_vault_tofu_state_passphrase"
	testSecretGitHubTokenPrefix       = "GH_TOKEN="
	testSecretAccessKeySuffix         = "-access-key-id"
	testSecretSecretKeySuffix         = "-secret-access-key"
	testSecretAppPasswordSuffix       = "-app-password"
	testSecretStatePassphraseSuffix   = "-encryption-passphrase"
	testSecretReadTokenSuffix         = "-read-token"
	testSecretPrivateKeySuffix        = "-private-key"
	testSecretKnownHostsSuffix        = "-known-hosts"
	testSecretReferenceObjectSuffix   = ":.github/terrakube/secrets/tack/tack-qa.json"
	testSecretGitPath                 = "/usr/bin/git"
	testSecretGitShowCommand          = "show"
	testSecretAssignmentSeparator     = "="
	testSecretFieldSeparator          = "/"
	testSecretValueSeparator          = "-"
)

func TestDeployResolvesOnlyItsVerifiedWorkspaceReferences(t *testing.T) {
	workspace := []string{
		qaTokenName + testSecretAssignmentSeparator + fakeToken,
		testSecretUnrelatedConnectToken,
		testSecretUnrelatedTofuValue,
	}
	base := []string{testSecretHomeAssignment, testSecretPathAssignment}
	var reads []string
	resolver := func(directory string, environment []string) commandRunner {
		want := append(
			slices.Clone(base),
			testSecretCacheAssignment,
			testSecretGenericTokenName+testSecretAssignmentSeparator+fakeToken,
		)
		if directory != testSecretRoot || !slices.Equal(environment, want) {
			t.Fatal("resolver did not receive exactly its isolated environment and account")
		}

		return func(_ context.Context, task command) error {
			if task.name != testSecretCLIPath || len(task.args) != testSecretReadArgumentCount ||
				task.args[0] != testSecretReadCommand ||
				task.args[1] != testSecretReadFlag ||
				!strings.HasPrefix(task.args[2], testSecretQAPrefix) {
				t.Fatalf("unexpected 1Password command: %v", task.args)
			}

			_, field, _ := strings.Cut(
				strings.TrimPrefix(task.args[2], testSecretQAPrefix),
				testSecretFieldSeparator,
			)
			reads = append(reads, task.args[2])
			_, err := io.WriteString(task.output, fakeValue+testSecretValueSeparator+field)

			return err
		}
	}
	secrets, err := resolveDeploymentSecrets(
		t.Context(),
		fakeReferences(t, referencesQA),
		referenceCommit,
		deploymentIdentity{service: testSecretService, deployment: testSecretQADeployment},
		workspace,
		resolver,
		testSecretRoot,
		base,
	)
	if err != nil || len(reads) != testSecretExpectedFieldCount {
		t.Fatalf("resolved %d fields, error = %v; want seven fields", len(reads), err)
	}

	assertDeploymentEnvironments(t, base, secrets)
}

func assertDeploymentEnvironments(t *testing.T, base []string, secrets deploymentSecrets) {
	t.Helper()
	tofu, install := secrets.commandEnvironments(base, testSecretAgentSocket)
	common := append(slices.Clone(base), testSecretSocketAssignment, testSecretAutomationAssignment)
	expectedTofu := append(
		slices.Clone(common),
		testSecretAWSAccessKeyVariable+testSecretAssignmentSeparator+fakeValue+testSecretAccessKeySuffix,
		strings.Join(
			[]string{testSecretAWSSecretKeyVariable, fakeValue + testSecretSecretKeySuffix},
			testSecretAssignmentSeparator,
		),
		strings.Join(
			[]string{testSecretAppPasswordVariable, fakeValue + testSecretAppPasswordSuffix},
			testSecretAssignmentSeparator,
		),
		strings.Join(
			[]string{
				testSecretStatePassphraseVariable,
				fakeValue + testSecretStatePassphraseSuffix,
			},
			testSecretAssignmentSeparator,
		),
		testSecretEnvironmentVariable+testSecretEnvironmentInputs,
	)
	if !slices.Equal(tofu, expectedTofu) {
		t.Fatal(
			"configsctl OpenTofu environment omitted a declared input or included unrelated credentials",
		)
	}

	if !slices.Equal(
		install,
		append(common, testSecretGitHubTokenPrefix+fakeValue+testSecretReadTokenSuffix),
	) {
		t.Fatal("configsctl provider installation received unexpected credentials")
	}

	if secrets.sshPrivateKey != fakeValue+testSecretPrivateKeySuffix ||
		secrets.knownHosts != fakeValue+testSecretKnownHostsSuffix {
		t.Fatal("resolver did not return SSH inputs separately")
	}
}

func TestDeployRejectsInvalidWorkspaceSecretsBeforeStartingResolver(t *testing.T) {
	valid := []string{qaTokenName + testSecretAssignmentSeparator + fakeToken}
	for _, test := range []struct {
		name        string
		document    string
		environment []string
		wantError   error
	}{
		{"missing token", referencesQA, nil, errResolverScope},
		{
			"wrong workspace token",
			referencesQA,
			[]string{testSecretProdTokenName + testSecretAssignmentSeparator + fakeToken},
			errResolverScope,
		},
		{
			"generic token",
			referencesQA,
			[]string{testSecretGenericTokenName + testSecretAssignmentSeparator + fakeToken},
			errResolverScope,
		},
		{
			"two workspace tokens",
			referencesQA,
			append(
				slices.Clone(valid),
				testSecretProdTokenName+testSecretAssignmentSeparator+fakeToken,
			),
			errResolverScope,
		},
		{
			"other deployment",
			strings.ReplaceAll(referencesQA, testSecretQADeployment, testSecretProdDeployment),
			valid,
			errReference,
		},
		{
			"other vault",
			strings.Replace(referencesQA, testSecretQAPrefix, testSecretProdPrefix, 1),
			valid,
			errReference,
		},
		{
			"resolver token reference",
			strings.Replace(
				referencesQA,
				testSecretAppPasswordVariable,
				testSecretGenericTokenName,
				1,
			),
			valid,
			errReference,
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				resolver := func(string, []string) commandRunner {
					t.Fatal("invalid workspace input started a resolver")

					return nil
				}
				_, err := resolveDeploymentSecrets(
					t.Context(),
					fakeReferences(t, test.document),
					referenceCommit,
					deploymentIdentity{
						service:    testSecretService,
						deployment: testSecretQADeployment,
					},
					test.environment,
					resolver,
					testSecretRoot,
					nil,
				)
				if !errors.Is(err, test.wantError) {
					t.Fatalf("resolve deployment secrets: %v; want %v", err, test.wantError)
				}
			},
		)
	}
}

func TestDeployDoesNotExposeTheResolverResponseWhenReadFails(t *testing.T) {
	resolver := func(string, []string) commandRunner {
		return func(_ context.Context, task command) error {
			_, _ = io.WriteString(task.output, fakeValue)

			return errors.New(fakeToken)
		}
	}
	_, err := resolveDeploymentSecrets(
		t.Context(),
		fakeReferences(t, referencesQA),
		referenceCommit,
		deploymentIdentity{service: testSecretService, deployment: testSecretQADeployment},
		[]string{
			qaTokenName + testSecretAssignmentSeparator + fakeToken,
		},
		resolver,
		testSecretRoot,
		nil,
	)
	if !errors.Is(err, errSecretRead) || strings.Contains(err.Error(), fakeToken) ||
		strings.Contains(
			err.Error(),
			fakeValue,
		) || !strings.Contains(err.Error(), testSecretAWSAccessKeyVariable) {
		t.Fatal("resolver failure did not identify only affected variable")
	}
}

func fakeReferences(t *testing.T, document string) commandRunner {
	t.Helper()

	return func(_ context.Context, task command) error {
		object := referenceCommit + testSecretReferenceObjectSuffix
		if task.name != testSecretGitPath ||
			!slices.Equal(task.args, []string{testSecretGitShowCommand, object}) {
			t.Fatalf("did not read selected references from verified revision: %v", task.args)
		}

		_, err := io.WriteString(task.output, document)

		return err
	}
}
