package terrakubequeue

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
)

const (
	reportingAppIDEnv  = "TERRAKUBE_REPORTING_APP_ID"
	reportingAppPEMEnv = "TERRAKUBE_REPORTING_PRIVATE_KEY"
	jwtClockSkew       = time.Minute
	jwtLifetime        = 10 * time.Minute
	githubWriteAccess  = "write"
)

var (
	errInvalidAppPEM = errors.New(
		"reporting GitHub App PEM must contain an RSA private key",
	)
	errMissingInstallationID = errors.New(
		"GitHub did not return an installation ID for repository",
	)
	errMissingInstallationTok = errors.New("GitHub did not return an installation token")
)

func (reports *releaseReports) repositoryToken(
	ctx context.Context,
	deps Dependencies,
	repository string,
) (string, error) {
	if token := strings.TrimSpace(deps.Environment(reportingAuthEnv)); token != "" {
		return token, nil
	}

	if cached, ok := reports.tokens[repository]; ok {
		return cached, nil
	}

	appID := strings.TrimSpace(deps.Environment(reportingAppIDEnv))
	rawPEM := strings.TrimSpace(deps.Environment(reportingAppPEMEnv))
	if appID == "" || rawPEM == "" {
		return "", errMissingReporter
	}

	signedJWT, err := signGitHubAppJWT(appID, rawPEM, time.Now())
	if err != nil {
		slog.ErrorContext(ctx, "sign GitHub App JWT", "repository", repository, "err", err)

		return "", err
	}

	appClient, err := newGitHubClientWithToken(
		deps.Environment,
		repository,
		signedJWT,
		deps.HTTPClient,
	)
	if err != nil {
		return "", err
	}

	installation, _, err := appClient.api.Apps.GetRepositoryInstallation(
		ctx,
		appClient.owner,
		appClient.repo,
	)
	if err != nil {
		slog.ErrorContext(ctx, "find GitHub App installation", "repository", repository, "err", err)

		return "", fmt.Errorf("find GitHub App installation for %s: %w", repository, err)
	}

	installationID := installation.GetID()
	if installationID == 0 {
		return "", errMissingInstallationID
	}

	token, _, err := appClient.api.Apps.CreateInstallationToken(
		ctx,
		installationID,
		&github.InstallationTokenOptions{
			Repositories: []string{appClient.repo},
			Permissions: &github.InstallationPermissions{
				Checks:      new(githubWriteAccess),
				Deployments: new(githubWriteAccess),
			},
		},
	)
	if err != nil {
		slog.ErrorContext(ctx, "create GitHub App token", "repository", repository, "err", err)

		return "", fmt.Errorf("create GitHub App token for %s: %w", repository, err)
	}

	value := strings.TrimSpace(token.GetToken())
	if value == "" {
		return "", errMissingInstallationTok
	}

	if reports.tokens == nil {
		reports.tokens = map[string]string{}
	}

	reports.tokens[repository] = value

	return value, nil
}

func signGitHubAppJWT(appID, rawPEM string, now time.Time) (string, error) {
	privateKey, err := parseRSAPrivateKey(rawPEM)
	if err != nil {
		return "", err
	}

	headerJSON, err := json.Marshal(
		struct {
			Algorithm string `json:"alg"`
			Type      string `json:"typ"`
		}{
			Algorithm: "RS256",
			Type:      "JWT",
		},
	)
	if err != nil {
		slog.Error("encode GitHub App JWT header", "err", err)

		return "", fmt.Errorf("encode JWT header: %w", err)
	}

	claimsJSON, err := json.Marshal(
		struct {
			IssuedAt  int64  `json:"iat"`
			ExpiresAt int64  `json:"exp"`
			Issuer    string `json:"iss"`
		}{
			IssuedAt:  now.Add(-jwtClockSkew).Unix(),
			ExpiresAt: now.Add(jwtLifetime).Unix(),
			Issuer:    appID,
		},
	)
	if err != nil {
		slog.Error("encode GitHub App JWT claims", "err", err)

		return "", fmt.Errorf("encode JWT claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))

	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
	if err != nil {
		slog.Error("sign GitHub App JWT digest", "err", err)

		return "", fmt.Errorf("sign JWT digest: %w", err)
	}

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func parseRSAPrivateKey(rawPEM string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(rawPEM))
	if block == nil {
		return nil, errInvalidAppPEM
	}

	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}

	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errInvalidAppPEM
	}

	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errInvalidAppPEM
	}

	return key, nil
}
