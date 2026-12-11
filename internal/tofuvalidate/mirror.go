// Package tofuvalidate discovers OpenTofu workspaces and validates them
// with optional GitHub-released provider mirrors.
package tofuvalidate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	providerAssetPrefix      = "terraform-provider-"
	defaultAPIBaseURL        = "https://api.github.com"
	githubAcceptJSON         = "application/vnd.github+json"
	githubAcceptOctetStream  = "application/octet-stream"
	acceptHeader             = "Accept"
	authorizationHeader      = "Authorization"
	userAgentHeader          = "User-Agent"
	userAgentValue           = "tofu-workflows"
	bearerPrefix             = "Bearer "
	maxChecksumFileBytes     = 1 << 20
	maxProviderArchiveBytes  = 256 << 20
	sha256HexLength          = 64
	minChecksumFields        = 2
	checksumPrefixRune       = "*"
	mirrorEntrySeparator     = "="
	sourcePathSeparator      = "/"
	mirrorDirPermissions     = 0o700
	mirrorFilePermissions    = 0o600
	hclConfigFilePermissions = 0o600
	versionPrefix            = "v"
)

var (
	errInvalidProviderMirror = errors.New("provider mirror entry must use <source>=<owner/repo>")
	errInvalidMirrorSource   = errors.New("provider mirror source is invalid")
	errInvalidMirrorRepo     = errors.New("provider mirror repository must be <owner>/<repo>")
	errMissingReleaseTag     = errors.New("GitHub release did not include a version tag")
	errUnexpectedHTTPStatus  = errors.New("GitHub request returned an unexpected HTTP status")
	errMissingReleaseAsset   = errors.New("GitHub release did not contain required asset")
	errMissingChecksum       = errors.New("SHA256SUMS did not list provider archive")
	errChecksumMismatch      = errors.New("provider archive SHA-256 did not match SHA256SUMS")
)

// ProviderMirror identifies an OpenTofu provider source and its GitHub release
// repository.
type ProviderMirror struct {
	Source      string
	Repository  string
	AssetPrefix string
}

type githubRelease struct {
	TagName string               `json:"tag_name"`
	Assets  []githubReleaseAsset `json:"assets"`
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	URL                string `json:"url"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// ParseProviderMirrors parses newline- and comma-separated provider mirror
// specifications into validated ProviderMirror entries.
//
// Each entry uses the form <source>=<owner/repo>. Whitespace around entries and
// empty entries are ignored, and AssetPrefix is derived as
// "terraform-provider-" followed by the final path segment of Source.
//
// Example: parse a mirror entry and inspect its derived asset prefix.
//
//	mirrors, err := tofuvalidate.ParseProviderMirrors(
//		"registry.opentofu.org/agoodkind/opadmin=agoodkind/onepassword-admin",
//	)
//	fmt.Println(err, mirrors[0].AssetPrefix) // <nil> terraform-provider-opadmin
func ParseProviderMirrors(raw string) ([]ProviderMirror, error) {
	entries := strings.FieldsFunc(
		raw,
		func(r rune) bool {
			return r == '\n' || r == '\r' || r == ','
		},
	)

	mirrors := make([]ProviderMirror, 0, len(entries))
	for _, entry := range entries {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}

		mirror, err := parseMirrorEntry(trimmed)
		if err != nil {
			return nil, err
		}

		mirrors = append(mirrors, mirror)
	}

	return mirrors, nil
}

func parseMirrorEntry(entry string) (ProviderMirror, error) {
	rawSource, rawRepo, hasEquals := strings.Cut(entry, mirrorEntrySeparator)
	if !hasEquals {
		slog.Error("invalid provider mirror entry", "entry", entry, "err", errInvalidProviderMirror)

		return ProviderMirror{}, fmt.Errorf("%w: %q", errInvalidProviderMirror, entry)
	}

	source := strings.TrimSpace(rawSource)
	repo := strings.TrimSpace(rawRepo)
	if source == "" || repo == "" || strings.Contains(repo, mirrorEntrySeparator) {
		slog.Error("invalid provider mirror entry", "entry", entry, "err", errInvalidProviderMirror)

		return ProviderMirror{}, fmt.Errorf("%w: %q", errInvalidProviderMirror, entry)
	}

	lastSeg, err := validateMirrorSource(source)
	if err != nil {
		return ProviderMirror{}, err
	}

	if err := validateMirrorRepo(repo); err != nil {
		return ProviderMirror{}, err
	}

	return ProviderMirror{
		Source:      source,
		Repository:  repo,
		AssetPrefix: providerAssetPrefix + lastSeg,
	}, nil
}

func validateMirrorSource(source string) (string, error) {
	if strings.ContainsAny(source, " \t\n\r\\") {
		slog.Error(
			"invalid provider mirror source",
			"source",
			source,
			"err",
			errInvalidMirrorSource,
		)

		return "", fmt.Errorf("%w: %q", errInvalidMirrorSource, source)
	}

	segments := strings.Split(source, sourcePathSeparator)
	if slices.Contains(segments, "") || slices.Contains(segments, ".") ||
		slices.Contains(segments, "..") {
		slog.Error(
			"invalid provider mirror source",
			"source",
			source,
			"err",
			errInvalidMirrorSource,
		)

		return "", fmt.Errorf("%w: %q", errInvalidMirrorSource, source)
	}

	return segments[len(segments)-1], nil
}

func validateMirrorRepo(repo string) error {
	if strings.ContainsAny(repo, " \t\n\r") {
		slog.Error(
			"invalid provider mirror repository",
			"repository",
			repo,
			"err",
			errInvalidMirrorRepo,
		)

		return fmt.Errorf("%w: %q", errInvalidMirrorRepo, repo)
	}

	owner, name, hasSlash := strings.Cut(repo, sourcePathSeparator)
	if !hasSlash || owner == "" || name == "" || strings.Contains(name, sourcePathSeparator) {
		slog.Error(
			"invalid provider mirror repository",
			"repository",
			repo,
			"err",
			errInvalidMirrorRepo,
		)

		return fmt.Errorf("%w: %q", errInvalidMirrorRepo, repo)
	}

	return nil
}

func installMirrors(
	ctx context.Context,
	client *http.Client,
	apiBaseURL string,
	githubToken string,
	mirrorDir string,
	goos string,
	goarch string,
	mirrors []ProviderMirror,
) error {
	baseURL := strings.TrimRight(strings.TrimSpace(apiBaseURL), sourcePathSeparator)
	if baseURL == "" {
		baseURL = defaultAPIBaseURL
	}

	apiHost := parsedHost(baseURL)

	for _, mirror := range mirrors {
		if err := installMirror(
			ctx,
			client,
			baseURL,
			apiHost,
			githubToken,
			mirrorDir,
			goos,
			goarch,
			mirror,
		); err != nil {
			return err
		}
	}

	return nil
}

func installMirror(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	apiHost string,
	githubToken string,
	mirrorDir string,
	goos string,
	goarch string,
	mirror ProviderMirror,
) error {
	slog.DebugContext(
		ctx,
		"installing provider mirror",
		"source",
		mirror.Source,
		"repository",
		mirror.Repository,
	)

	release, err := fetchLatestRelease(ctx, client, baseURL, githubToken, mirror.Repository)
	if err != nil {
		return err
	}

	archiveName, archiveAsset, sumsAsset, err := resolveMirrorAssets(
		ctx,
		release,
		mirror,
		goos,
		goarch,
	)
	if err != nil {
		return err
	}

	sumsData, err := downloadAsset(
		ctx,
		client,
		apiHost,
		githubToken,
		sumsAsset,
		maxChecksumFileBytes,
	)
	if err != nil {
		return err
	}

	expectedHash, err := lookupChecksum(sumsData, archiveName)
	if err != nil {
		return err
	}

	archiveData, err := downloadAsset(
		ctx,
		client,
		apiHost,
		githubToken,
		archiveAsset,
		maxProviderArchiveBytes,
	)
	if err != nil {
		return err
	}

	if err := verifyChecksum(archiveData, expectedHash, archiveName); err != nil {
		return err
	}

	return writeMirrorArchive(ctx, mirrorDir, mirror.Source, archiveName, archiveData)
}

func resolveMirrorAssets(
	ctx context.Context,
	release githubRelease,
	mirror ProviderMirror,
	goos string,
	goarch string,
) (string, githubReleaseAsset, githubReleaseAsset, error) {
	version := strings.TrimPrefix(strings.TrimSpace(release.TagName), versionPrefix)
	if version == "" {
		slog.ErrorContext(
			ctx,
			"missing GitHub release tag",
			"repository",
			mirror.Repository,
			"err",
			errMissingReleaseTag,
		)

		return "", githubReleaseAsset{}, githubReleaseAsset{}, fmt.Errorf(
			"%w: %s",
			errMissingReleaseTag,
			mirror.Repository,
		)
	}

	archiveName := fmt.Sprintf("%s_%s_%s_%s.zip", mirror.AssetPrefix, version, goos, goarch)
	sumsName := fmt.Sprintf("%s_%s_SHA256SUMS", mirror.AssetPrefix, version)

	archiveAsset, err := findReleaseAsset(release.Assets, archiveName)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"missing release archive asset",
			"repository",
			mirror.Repository,
			"asset",
			archiveName,
			"err",
			err,
		)

		return "", githubReleaseAsset{}, githubReleaseAsset{}, fmt.Errorf(
			"%w: %s (%s)",
			err,
			archiveName,
			mirror.Repository,
		)
	}

	sumsAsset, err := findReleaseAsset(release.Assets, sumsName)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"missing release checksum asset",
			"repository",
			mirror.Repository,
			"asset",
			sumsName,
			"err",
			err,
		)

		return "", githubReleaseAsset{}, githubReleaseAsset{}, fmt.Errorf(
			"%w: %s (%s)",
			err,
			sumsName,
			mirror.Repository,
		)
	}

	return archiveName, archiveAsset, sumsAsset, nil
}

func fetchLatestRelease(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	githubToken string,
	repository string,
) (githubRelease, error) {
	endpoint := baseURL + "/repos/" + repository + "/releases/latest"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"create GitHub release request",
			"repository",
			repository,
			"err",
			err,
		)

		return githubRelease{}, fmt.Errorf("create GitHub release request: %w", err)
	}

	req.Header.Set(acceptHeader, githubAcceptJSON)
	req.Header.Set(userAgentHeader, userAgentValue)
	if token := strings.TrimSpace(githubToken); token != "" {
		req.Header.Set(authorizationHeader, bearerPrefix+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		slog.ErrorContext(ctx, "fetch GitHub release", "repository", repository, "err", err)

		return githubRelease{}, fmt.Errorf("fetch GitHub release %s: %w", repository, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return githubRelease{}, fmt.Errorf(
			"%w: %s returned %s",
			errUnexpectedHTTPStatus,
			endpoint,
			resp.Status,
		)
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		slog.ErrorContext(ctx, "decode GitHub release", "repository", repository, "err", err)

		return githubRelease{}, fmt.Errorf("decode GitHub release %s: %w", repository, err)
	}

	return release, nil
}

func findReleaseAsset(assets []githubReleaseAsset, name string) (githubReleaseAsset, error) {
	for _, asset := range assets {
		if asset.Name == name && (asset.URL != "" || asset.BrowserDownloadURL != "") {
			return asset, nil
		}
	}

	return githubReleaseAsset{}, errMissingReleaseAsset
}

func downloadAsset(
	ctx context.Context,
	client *http.Client,
	apiHost string,
	githubToken string,
	asset githubReleaseAsset,
	limit int64,
) ([]byte, error) {
	targetURL, accept := resolveAssetEndpoint(asset, githubToken)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		slog.ErrorContext(ctx, "create asset request", "asset", asset.Name, "err", err)

		return nil, fmt.Errorf("create asset request %s: %w", asset.Name, err)
	}

	req.Header.Set(userAgentHeader, userAgentValue)
	if accept != "" {
		req.Header.Set(acceptHeader, accept)
	}

	if token := strings.TrimSpace(githubToken); token != "" && parsedHost(targetURL) == apiHost {
		req.Header.Set(authorizationHeader, bearerPrefix+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		slog.ErrorContext(ctx, "download asset", "asset", asset.Name, "err", err)

		return nil, fmt.Errorf("download asset %s: %w", asset.Name, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(
			"%w: %s returned %s",
			errUnexpectedHTTPStatus,
			asset.Name,
			resp.Status,
		)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		slog.ErrorContext(ctx, "read asset response", "asset", asset.Name, "err", err)

		return nil, fmt.Errorf("read asset %s: %w", asset.Name, err)
	}

	return data, nil
}

func resolveAssetEndpoint(asset githubReleaseAsset, githubToken string) (string, string) {
	if strings.TrimSpace(githubToken) != "" && asset.URL != "" {
		return asset.URL, githubAcceptOctetStream
	}

	if asset.BrowserDownloadURL != "" {
		return asset.BrowserDownloadURL, ""
	}

	return asset.URL, githubAcceptOctetStream
}

func parsedHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}

	return u.Host
}

func lookupChecksum(sumsData []byte, archiveName string) (string, error) {
	for line := range strings.SplitSeq(string(sumsData), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < minChecksumFields {
			continue
		}

		candidateName := strings.TrimPrefix(fields[1], checksumPrefixRune)
		if candidateName == archiveName && len(fields[0]) == sha256HexLength {
			return fields[0], nil
		}
	}

	slog.Error("missing provider checksum", "archive", archiveName, "err", errMissingChecksum)

	return "", fmt.Errorf("%w: %s", errMissingChecksum, archiveName)
}

func verifyChecksum(archiveData []byte, expectedHex, archiveName string) error {
	sum := sha256.Sum256(archiveData)

	actualHex := hex.EncodeToString(sum[:])
	if !strings.EqualFold(actualHex, expectedHex) {
		slog.Error(
			"provider checksum mismatch",
			"archive",
			archiveName,
			"got",
			actualHex,
			"want",
			expectedHex,
			"err",
			errChecksumMismatch,
		)

		return fmt.Errorf(
			"%w: %s got %s want %s",
			errChecksumMismatch,
			archiveName,
			actualHex,
			expectedHex,
		)
	}

	return nil
}

func writeMirrorArchive(
	ctx context.Context,
	mirrorDir string,
	source string,
	archiveName string,
	archiveData []byte,
) error {
	destDir := filepath.Join(mirrorDir, filepath.FromSlash(source))
	if err := os.MkdirAll(destDir, mirrorDirPermissions); err != nil {
		slog.ErrorContext(ctx, "create mirror directory", "dir", destDir, "err", err)

		return fmt.Errorf("create mirror directory %s: %w", destDir, err)
	}

	root, err := os.OpenRoot(destDir)
	if err != nil {
		slog.ErrorContext(ctx, "open mirror directory", "dir", destDir, "err", err)

		return fmt.Errorf("open mirror directory %s: %w", destDir, err)
	}

	defer func() { _ = root.Close() }()

	if err := root.WriteFile(archiveName, archiveData, mirrorFilePermissions); err != nil {
		slog.ErrorContext(ctx, "write mirror archive", "archive", archiveName, "err", err)

		return fmt.Errorf("write mirror archive %s: %w", archiveName, err)
	}

	return nil
}

func writeCLIConfig(
	configPath string,
	pluginCacheDir string,
	mirrorDir string,
	mirrors []ProviderMirror,
) error {
	slog.Debug("writing OpenTofu CLI configuration", "path", configPath, "mirrors", len(mirrors))

	var builder strings.Builder
	builder.WriteString("plugin_cache_dir = ")
	builder.WriteString(strconv.Quote(pluginCacheDir))
	builder.WriteString("\n")

	if len(mirrors) > 0 {
		quotedSources := make([]string, 0, len(mirrors))
		for _, mirror := range mirrors {
			quotedSources = append(quotedSources, strconv.Quote(mirror.Source))
		}

		sourceList := strings.Join(quotedSources, ", ")

		builder.WriteString("\nprovider_installation {\n")
		builder.WriteString("  filesystem_mirror {\n")
		builder.WriteString("    path    = ")
		builder.WriteString(strconv.Quote(mirrorDir))
		builder.WriteString("\n")
		builder.WriteString("    include = [")
		builder.WriteString(sourceList)
		builder.WriteString("]\n")
		builder.WriteString("  }\n")
		builder.WriteString("  direct {\n")
		builder.WriteString("    exclude = [")
		builder.WriteString(sourceList)
		builder.WriteString("]\n")
		builder.WriteString("  }\n")
		builder.WriteString("}\n")
	}

	cleaned := filepath.Clean(configPath)
	root, err := os.OpenRoot(filepath.Dir(cleaned))
	if err != nil {
		slog.Error("open CLI config directory", "path", cleaned, "err", err)

		return fmt.Errorf("open CLI config directory: %w", err)
	}

	defer func() { _ = root.Close() }()

	if err := root.WriteFile(
		filepath.Base(cleaned),
		[]byte(builder.String()),
		hclConfigFilePermissions,
	); err != nil {
		slog.Error("write CLI config", "path", cleaned, "err", err)

		return fmt.Errorf("write CLI config: %w", err)
	}

	return nil
}
