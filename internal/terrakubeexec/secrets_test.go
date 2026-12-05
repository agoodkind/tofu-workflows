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
	qaTokenName  = "OP_SERVICE_ACCOUNT_TOKEN_SHOP_QA"
	fakeToken    = "synthetic-resolver-token"
	fakeValue    = "synthetic-field-value"
	referencesQA = `{
		"version":2,
		"service":"shop",
		"deployment":"shop-qa",
		"application_vault":"shop-qa",
		"vaults":["shop-qa","proxmox-host-a","tofu-host-a-shop-qa","fixture-deployment-tools"],
		"service_account_env":"OP_SERVICE_ACCOUNT_TOKEN_SHOP_QA",
		"references":{
			"AWS_ACCESS_KEY_ID":"op://tofu-host-a-shop-qa/state/access-key-id",
			"AWS_SECRET_ACCESS_KEY":"op://tofu-host-a-shop-qa/state/secret-access-key",
			"CONFIGS_DEPLOY_PROVIDER_TOKEN":"op://fixture-deployment-tools/provider-releases/read-token",
			"CONFIGS_DEPLOY_SSH_PRIVATE_KEY":"op://proxmox-host-a/deployment-ssh/private-key",
			"TF_VAR_shop_qa_app_password":"op://shop-qa/database/app-password",
			"TF_VAR_vault_tofu_state_passphrase":"op://tofu-host-a-shop-qa/state/encryption-passphrase"
		}
	}`

	testSecretProdTokenName           = "OP_SERVICE_ACCOUNT_TOKEN_SHOP_PROD"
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
	testSecretExpectedFieldCount      = 6
	testSecretQAPrefix                = "op://shop-qa/"
	testSecretProdPrefix              = "op://shop-prod/"
	testSecretRoot                    = "/private"
	testSecretService                 = "shop"
	testSecretQADeployment            = "shop-qa"
	testSecretProdDeployment          = "shop-prod"
	testSecretAgentSocket             = "/private/agent.sock"
	testSecretSocketAssignment        = "SSH_AUTH_SOCK=/private/agent.sock"
	testSecretAutomationAssignment    = "TF_IN_AUTOMATION=1"
	testSecretAWSAccessKeyVariable    = "AWS_ACCESS_KEY_ID"
	testSecretAWSSecretKeyVariable    = "AWS_SECRET_ACCESS_KEY"
	testSecretAppPasswordVariable     = "TF_VAR_shop_qa_app_password"
	testSecretStatePassphraseVariable = "TF_VAR_vault_tofu_state_passphrase"
	testSecretEnvironmentVariable     = "CONFIGSCTL_TOFU_SECRET_ENVIRONMENT"
	testSecretEnvironmentInputs       = "=AWS_ACCESS_KEY_ID,AWS_SECRET_ACCESS_KEY,TF_VAR_shop_qa_app_password,TF_VAR_vault_tofu_state_passphrase"
	testSecretGitHubTokenPrefix       = "GH_TOKEN="
	testSecretAccessKeySuffix         = "-access-key-id"
	testSecretSecretKeySuffix         = "-secret-access-key"
	testSecretAppPasswordSuffix       = "-app-password"
	testSecretStatePassphraseSuffix   = "-encryption-passphrase"
	testSecretReadTokenSuffix         = "-read-token"
	testSecretPrivateKeySuffix        = "-private-key"
	testKnownHosts                    = "host.invalid ssh-ed25519 public-key-fixture"
	testKnownHostsPath                = ".github/terrakube/secrets/shop/shop-qa.known_hosts"
	testSecretReferencePath           = ".github/terrakube/secrets/shop/shop-qa.json"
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
				!strings.HasPrefix(task.args[2], secretReferenceScheme) {
				t.Fatalf("unexpected 1Password command: %v", task.args)
			}

			field := task.args[2][strings.LastIndex(task.args[2], testSecretFieldSeparator)+1:]
			reads = append(reads, task.args[2])
			_, err := io.WriteString(task.output, fakeValue+testSecretValueSeparator+field)

			return err
		}
	}
	secrets, err := resolveDeploymentSecrets(
		t.Context(),
		fakeReferences(t, referencesQA),
		deploymentIdentity{service: testSecretService, deployment: testSecretQADeployment},
		workspace,
		resolver,
		testSecretRoot,
		base,
	)
	if err != nil || len(reads) != testSecretExpectedFieldCount {
		t.Fatalf(
			"resolved %d fields, error = %v; want %d fields",
			len(reads),
			err,
			testSecretExpectedFieldCount,
		)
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
		secrets.knownHosts != testKnownHosts+lineSeparator {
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
			"other app environment declared as a vault",
			strings.Replace(
				referencesQA,
				`"vaults":["shop-qa",`,
				`"vaults":["shop-qa","shop-prod",`,
				1,
			),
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

func fakeReferences(t *testing.T, document string) trackedFileReader {
	t.Helper()

	return func(path string) (string, error) {
		if path == testKnownHostsPath {
			return testKnownHosts, nil
		}

		if path != testSecretReferencePath {
			t.Fatalf("read %s, want verified deployment secret references or SSH host keys", path)
		}

		return document, nil
	}
}
