// Each executor run resolves credentials from scoped 1Password vaults for its workspace.

package terrakubeexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"

	strictjson "sigs.k8s.io/json"
)

const (
	nullEnvironmentRune            = '\x00'
	secretsManifestVersion         = 2
	awsAccessKeyVariable           = "AWS_ACCESS_KEY_ID"
	awsSigningKeyVariable          = "AWS_SECRET_ACCESS_KEY"
	awsSessionVariable             = "AWS_SESSION_TOKEN"
	opCacheDisabledAssignment      = "OP_CACHE=false"
	tofuAutomationAssignment       = "TF_IN_AUTOMATION=1"
	githubTokenEnvironmentPrefix   = "GH_TOKEN="
	environmentNameSeparator       = "_"
	deploymentNameSeparator        = "-"
	secretReferenceScheme          = "op://"
	referencePathSeparator         = "/"
	jsonFileExtension              = ".json"
	knownHostsExtension            = ".known_hosts"
	opReadCommand                  = "read"
	opNoNewlineFlag                = "--no-newline"
	currentDirectoryReference      = "."
	parentDirectoryReference       = ".."
	secretNameSeparator            = ","
	referenceFieldPartCount        = 2
	referenceSectionFieldPartCount = 3
	tofuVariableExpression         = "^TF_VAR_[A-Za-z_][A-Za-z0-9_]*$"
	referencePartExpression        = "^[A-Za-z0-9_ .-]+$"
	opCLI                          = "/usr/local/bin/op"
	serviceAccountEnvironment      = "OP_SERVICE_ACCOUNT_TOKEN"
	referencesDirectory            = ".github/terrakube/secrets/"
	runtimeInputsEnvironment       = "CONFIGSCTL_TOFU_SECRET_ENVIRONMENT"
	providerAccessEnvironment      = "CONFIGS_DEPLOY_PROVIDER_TOKEN"
	sshIdentityEnvironment         = "CONFIGS_DEPLOY_SSH_PRIVATE_KEY"
	stateEncryptionEnvironment     = "TF_VAR_vault_tofu_state_passphrase"
	maxReferenceBytes              = 65536
	minSecretBytes                 = 16
)

var (
	tofuVariable    = regexp.MustCompile(tofuVariableExpression)
	referencePart   = regexp.MustCompile(referencePartExpression)
	requiredSecrets = []string{
		providerAccessEnvironment,
		sshIdentityEnvironment,
		stateEncryptionEnvironment,
		awsAccessKeyVariable,
		awsSigningKeyVariable,
	}
	errReference     = errors.New("invalid Configs deployment secret reference manifest")
	errResolverScope = errors.New(
		"inject exactly one protected workspace 1Password service account token",
	)
	errSecretRead  = errors.New("1Password CLI could not resolve a required field")
	errSecretValue = errors.New(
		"1Password field is empty, larger than 64 KiB or invalid as an environment value",
	)
	errUnredactableValue = errors.New("1Password field is too short for configsctl redaction")
)

type secretManifest struct {
	Version           int               `json:"version"`
	Service           string            `json:"service"`
	Deployment        string            `json:"deployment"`
	ApplicationVault  string            `json:"application_vault"`
	Vaults            []string          `json:"vaults"`
	ServiceAccountEnv string            `json:"service_account_env"`
	References        map[string]string `json:"references"`
}

type deploymentSecrets struct {
	tofu               []string
	providerCredential string
	sshPrivateKey      string
	knownHosts         string
}

type runnerFactory func(string, []string) commandRunner

func resolveDeploymentSecrets(
	ctx context.Context,
	readFile trackedFileReader,
	identity deploymentIdentity,
	environment []string,
	resolver runnerFactory,
	directory string,
	isolated []string,
) (deploymentSecrets, error) {
	path := referencesDirectory + identity.service + referencePathSeparator + identity.deployment
	manifestText, err := readFile(path + jsonFileExtension)
	if err != nil {
		slog.ErrorContext(ctx, "Read deployment secret references", slog.Any(logErrorField, err))

		return deploymentSecrets{}, fmt.Errorf(
			"read Configs secret references for %s: %w",
			identity.deployment,
			err,
		)
	}

	manifest, err := unmarshalSecretManifest(manifestText, identity)
	if err != nil {
		return deploymentSecrets{}, err
	}

	token, err := workspaceServiceAccount(environment, manifest.ServiceAccountEnv)
	if err != nil {
		return deploymentSecrets{}, err
	}

	knownHosts, err := readFile(path + knownHostsExtension)
	if err != nil || strings.TrimSpace(knownHosts) == "" {
		return deploymentSecrets{}, fmt.Errorf(
			"%w: commit SSH host keys for %s",
			errReference,
			identity.deployment,
		)
	}

	resolverEnvironment := append(
		slices.Clone(isolated),
		opCacheDisabledAssignment,
		serviceAccountEnvironment+environmentAssignmentSeparator+token,
	)
	client := resolver(directory, resolverEnvironment)

	secrets, err := readDeploymentSecrets(ctx, client, manifest.References)
	secrets.knownHosts = strings.TrimSpace(knownHosts) + lineSeparator

	return secrets, err
}

func (secrets deploymentSecrets) commandEnvironments(
	base []string,
	socket string,
) (tofu, install []string) {
	deployment := append(
		slices.Clone(base),
		sshSocketEnvironmentPrefix+socket,
		tofuAutomationAssignment,
	)

	return append(slices.Clone(deployment), secrets.tofu...),
		append(deployment, githubTokenEnvironmentPrefix+secrets.providerCredential)
}

func unmarshalSecretManifest(raw string, identity deploymentIdentity) (secretManifest, error) {
	var manifest secretManifest
	if len(raw) > maxReferenceBytes {
		slog.Error("Reject oversized secret manifest", slog.Any(logErrorField, errReference))

		return manifest, fmt.Errorf("%w: manifest exceeds 64 KiB", errReference)
	}

	strictErrors, decodeErr := strictjson.UnmarshalStrict([]byte(raw), &manifest)
	if decodeErr != nil || len(strictErrors) > 0 {
		return manifest, fmt.Errorf(
			"%w: use manifest version %d",
			errReference,
			secretsManifestVersion,
		)
	}

	deploymentName := strings.ReplaceAll(
		identity.deployment,
		deploymentNameSeparator,
		environmentNameSeparator,
	)
	expectedToken := serviceAccountEnvironment + environmentNameSeparator + strings.ToUpper(
		deploymentName,
	)
	if manifest.Version != secretsManifestVersion || manifest.Service != identity.service ||
		manifest.Deployment != identity.deployment ||
		manifest.ServiceAccountEnv != expectedToken {
		return manifest, fmt.Errorf(
			"%w: service, deployment and token must match verified enrollment",
			errReference,
		)
	}

	if err := validateVaults(manifest.Vaults, manifest.ApplicationVault, identity); err != nil {
		return manifest, err
	}

	for _, name := range requiredSecrets {
		if manifest.References[name] == "" {
			return manifest, fmt.Errorf(
				"%w: declare %s for %s",
				errReference,
				name,
				identity.deployment,
			)
		}
	}

	for name, reference := range manifest.References {
		if !allowedSecretVariable(name) {
			return manifest, fmt.Errorf(
				"%w: use only supported environment variables",
				errReference,
			)
		}

		if !validSecretReference(reference, manifest.Vaults) {
			return manifest, fmt.Errorf(
				"%w: %s must reference a field in a declared vault",
				errReference,
				name,
			)
		}
	}

	return manifest, nil
}

func validateVaults(vaults []string, applicationVault string, identity deploymentIdentity) error {
	seen := make(map[string]bool, len(vaults))
	appPrefix := identity.service + deploymentNameSeparator
	if !strings.HasPrefix(applicationVault, appPrefix) || applicationVault == appPrefix {
		err := fmt.Errorf(
			"%w: declare an environment vault for application %s",
			errReference,
			identity.service,
		)
		slog.Error("Validate application vault", "err", err)

		return err
	}

	for _, vault := range vaults {
		if !enrollmentName.MatchString(vault) || seen[vault] ||
			(strings.HasPrefix(vault, appPrefix) && vault != applicationVault) {
			err := fmt.Errorf(
				"%w: declare distinct vaults for deployment %s",
				errReference,
				identity.deployment,
			)
			slog.Error("Validate deployment vaults", "err", err)

			return err
		}

		seen[vault] = true
	}

	if !seen[applicationVault] {
		err := fmt.Errorf(
			"%w: include application vault in deployment %s",
			errReference,
			identity.deployment,
		)
		slog.Error("Validate application vault", "err", err)

		return err
	}

	return nil
}

func allowedSecretVariable(name string) bool {
	return tofuVariable.MatchString(name) || slices.Contains(requiredSecrets, name) ||
		name == awsSessionVariable
}

func validSecretReference(reference string, vaults []string) bool {
	location, ok := strings.CutPrefix(reference, secretReferenceScheme)
	vault, field, separated := strings.Cut(location, referencePathSeparator)
	if !ok || !separated || !slices.Contains(vaults, vault) {
		return false
	}

	parts := strings.Split(field, referencePathSeparator)
	if len(parts) != referenceFieldPartCount && len(parts) != referenceSectionFieldPartCount {
		return false
	}

	for _, part := range parts {
		if part == currentDirectoryReference || part == parentDirectoryReference ||
			strings.TrimSpace(part) != part || !referencePart.MatchString(part) {
			return false
		}
	}

	return true
}

func workspaceServiceAccount(environment []string, expected string) (string, error) {
	var token string

	for _, entry := range environment {
		name, value, _ := strings.Cut(entry, environmentAssignmentSeparator)
		if name != serviceAccountEnvironment &&
			!strings.HasPrefix(name, serviceAccountEnvironment+environmentNameSeparator) {
			continue
		}

		if name != expected || token != "" || strings.TrimSpace(value) == "" {
			slog.Error(
				"Reject workspace service account",
				slog.Any(logErrorField, errResolverScope),
			)

			return "", fmt.Errorf("%w in %s", errResolverScope, expected)
		}

		token = value
	}

	if token == "" {
		slog.Error("Missing workspace service account", slog.Any(logErrorField, errResolverScope))

		return "", fmt.Errorf("%w in %s", errResolverScope, expected)
	}

	return token, nil
}

func readDeploymentSecrets(
	ctx context.Context,
	client commandRunner,
	references map[string]string,
) (deploymentSecrets, error) {
	var secrets deploymentSecrets
	var tofuNames []string

	for _, name := range slices.Sorted(maps.Keys(references)) {
		var output secretOutput
		if err := client(
			ctx,
			command{
				name:   opCLI,
				args:   []string{opReadCommand, opNoNewlineFlag, references[name]},
				output: &output,
			},
		); err != nil {
			slog.ErrorContext(ctx, "Read deployment field", slog.Any(logErrorField, errSecretRead))

			return deploymentSecrets{}, fmt.Errorf("%w: %s", errSecretRead, name)
		}

		value := output.String()
		if strings.TrimSpace(value) == "" || strings.ContainsRune(value, nullEnvironmentRune) {
			return deploymentSecrets{}, fmt.Errorf("%w: %s", errSecretValue, name)
		}

		switch name {
		case providerAccessEnvironment:
			secrets.providerCredential = value
		case sshIdentityEnvironment:
			secrets.sshPrivateKey = value
		default:
			if len(value) < minSecretBytes {
				return deploymentSecrets{}, fmt.Errorf(
					"%w: %s requires %d bytes",
					errUnredactableValue,
					name,
					minSecretBytes,
				)
			}

			secrets.tofu = append(secrets.tofu, name+environmentAssignmentSeparator+value)
			tofuNames = append(tofuNames, name)
		}
	}

	secrets.tofu = append(
		secrets.tofu,
		runtimeInputsEnvironment+environmentAssignmentSeparator+strings.Join(
			tofuNames,
			secretNameSeparator,
		),
	)

	return secrets, nil
}

type secretOutput struct {
	strings.Builder
}

func (output *secretOutput) Write(data []byte) (int, error) {
	if output.Len()+len(data) > maxReferenceBytes {
		return 0, errSecretValue
	}

	written, err := output.Builder.Write(data)
	if err != nil {
		return written, fmt.Errorf("buffer 1Password field: %w", err)
	}

	return written, nil
}
