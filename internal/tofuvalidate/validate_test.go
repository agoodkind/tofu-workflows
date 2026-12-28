package tofuvalidate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseProviderMirrors(t *testing.T) {
	t.Run(
		"parses comma and newline separated entries",
		func(t *testing.T) {
			raw := "\n  registry.tf.infra.goodkind.io/goodkind/pveguest = agoodkind/terraform-provider-pveguest , \n" +
				"  registry.opentofu.org/agoodkind/opadmin=agoodkind/onepassword-admin  \n,\n"

			mirrors, err := ParseProviderMirrors(raw)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			want := []ProviderMirror{
				{
					Source:      "registry.tf.infra.goodkind.io/goodkind/pveguest",
					Repository:  "agoodkind/terraform-provider-pveguest",
					AssetPrefix: "terraform-provider-pveguest",
				},
				{
					Source:      "registry.opentofu.org/agoodkind/opadmin",
					Repository:  "agoodkind/onepassword-admin",
					AssetPrefix: "terraform-provider-opadmin",
				},
			}
			if !reflect.DeepEqual(mirrors, want) {
				t.Fatalf("got %+v, want %+v", mirrors, want)
			}
		},
	)

	t.Run(
		"ignores blank input",
		func(t *testing.T) {
			mirrors, err := ParseProviderMirrors("  \n , \t ")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(mirrors) != 0 {
				t.Fatalf("expected empty slice, got %+v", mirrors)
			}
		},
	)

	t.Run(
		"rejects malformed entries with sentinel errors",
		func(t *testing.T) {
			for _, tc := range []struct {
				name string
				raw  string
				want error
			}{
				{
					name: "missing equals",
					raw:  "registry.opentofu.org/agoodkind/opadmin",
					want: errInvalidProviderMirror,
				},
				{
					name: "empty source",
					raw:  "=agoodkind/onepassword-admin",
					want: errInvalidProviderMirror,
				},
				{
					name: "empty repo",
					raw:  "registry.opentofu.org/agoodkind/opadmin=",
					want: errInvalidProviderMirror,
				},
				{
					name: "invalid source segment",
					raw:  "registry.opentofu.org//opadmin=agoodkind/onepassword-admin",
					want: errInvalidMirrorSource,
				},
				{
					name: "dotdot source traversal",
					raw:  "../../tmp/evil=owner/repo",
					want: errInvalidMirrorSource,
				},
				{
					name: "dot source segment",
					raw:  "registry.example.com/./provider=owner/repo",
					want: errInvalidMirrorSource,
				},
				{
					name: "backslash in source",
					raw:  "registry.example.com/..\\evil=owner/repo",
					want: errInvalidMirrorSource,
				},
				{
					name: "missing repo slash",
					raw:  "registry.opentofu.org/agoodkind/opadmin=onepassword-admin",
					want: errInvalidMirrorRepo,
				},
				{
					name: "extra repo slash",
					raw:  "registry.opentofu.org/agoodkind/opadmin=agoodkind/repo/extra",
					want: errInvalidMirrorRepo,
				},
			} {
				t.Run(
					tc.name,
					func(t *testing.T) {
						_, err := ParseProviderMirrors(tc.raw)
						if !errors.Is(err, tc.want) {
							t.Fatalf("got error %v, want %v", err, tc.want)
						}
					},
				)
			}
		},
	)
}

func TestDiscoverWorkspaces(t *testing.T) {
	root := t.TempDir()

	writeTestFile(t, filepath.Join(root, "alpha", "providers.tf"), `provider "onepassword" {}`)
	writeTestFile(
		t,
		filepath.Join(root, "beta", "sub", "main.tf"),
		`
resource "null_resource" "test" {}
provider "proxmox" {}
`,
	)
	writeTestFile(
		t,
		filepath.Join(root, "commented", "main.tf"),
		`
# provider "ignored" {}
/*
provider "also_ignored" {}
*/
resource "null_resource" "ok" {
  provider = proxmox.alias
}
`,
	)
	writeTestFile(t, filepath.Join(root, "modules", "shared", "main.tf"), `provider "proxmox" {}`)
	writeTestFile(t, filepath.Join(root, "hosts", "host-a", "main.tf"), `provider "proxmox" {}`)
	writeTestFile(t, filepath.Join(root, "sites", "site-a", "main.tf"), `provider "proxmox" {}`)
	writeTestFile(t, filepath.Join(root, ".hidden", "main.tf"), `provider "proxmox" {}`)

	workspaces, err := discoverWorkspaces(root, []string{"modules", "hosts", "sites"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{
		filepath.Join(root, "alpha"),
		filepath.Join(root, "beta", "sub"),
	}
	if !reflect.DeepEqual(workspaces, want) {
		t.Fatalf("got %v, want %v", workspaces, want)
	}

	emptyRoot := t.TempDir()
	writeTestFile(t, filepath.Join(emptyRoot, "modules", "m", "main.tf"), `provider "proxmox" {}`)
	if _, err := discoverWorkspaces(
		emptyRoot,
		[]string{"modules"},
	); !errors.Is(err, errNoWorkspaces) {
		t.Fatalf("got error %v, want %v", err, errNoWorkspaces)
	}
}

func TestInstallMirrors(t *testing.T) {
	mirror := ProviderMirror{
		Source:      "registry.opentofu.org/agoodkind/opadmin",
		Repository:  "agoodkind/onepassword-admin",
		AssetPrefix: "terraform-provider-opadmin",
	}
	archiveName := "terraform-provider-opadmin_0.2.0_linux_amd64.zip"
	sumsName := "terraform-provider-opadmin_0.2.0_SHA256SUMS"
	archiveBytes := []byte("fake-zip-payload")
	sum := sha256.Sum256(archiveBytes)
	validHash := hex.EncodeToString(sum[:])

	t.Run(
		"downloads and verifies archive with Bearer token and star checksum prefix",
		func(t *testing.T) {
			var sawAuth string
			var srv *httptest.Server
			srv = httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/repos/agoodkind/onepassword-admin/releases/latest":
						sawAuth = r.Header.Get("Authorization")
						if got := r.Header.Get("Accept"); got != githubAcceptJSON {
							t.Fatalf("Accept header = %q, want %q", got, githubAcceptJSON)
						}

						_ = json.NewEncoder(w).Encode(githubRelease{
							TagName: "v0.2.0",
							Assets: []githubReleaseAsset{
								{
									Name:               archiveName,
									BrowserDownloadURL: srv.URL + "/download/" + archiveName,
								},
								{
									Name:               sumsName,
									BrowserDownloadURL: srv.URL + "/download/" + sumsName,
								},
							},
						})
					case "/download/" + sumsName:
						_, _ = w.Write([]byte(validHash + " *" + archiveName + "\n"))
					case "/download/" + archiveName:
						_, _ = w.Write(archiveBytes)
					default:
						http.NotFound(w, r)
					}
				}),
			)
			defer srv.Close()

			mirrorDir := t.TempDir()
			err := installMirrors(
				t.Context(),
				srv.Client(),
				srv.URL,
				"secret-token",
				mirrorDir,
				"linux",
				"amd64",
				[]ProviderMirror{mirror},
			)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if sawAuth != "Bearer secret-token" {
				t.Fatalf("Authorization header = %q, want Bearer secret-token", sawAuth)
			}

			installedPath := filepath.Join(
				mirrorDir,
				filepath.FromSlash(mirror.Source),
				archiveName,
			)
			gotBytes, err := os.ReadFile(installedPath)
			if err != nil {
				t.Fatalf("read installed archive: %v", err)
			}

			if !bytes.Equal(gotBytes, archiveBytes) {
				t.Fatalf("installed archive bytes mismatch")
			}
		},
	)

	t.Run(
		"fails on SHA-256 mismatch",
		func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/repos/agoodkind/onepassword-admin/releases/latest":
						_ = json.NewEncoder(w).Encode(githubRelease{
							TagName: "v0.2.0",
							Assets: []githubReleaseAsset{
								{
									Name:               archiveName,
									BrowserDownloadURL: srv.URL + "/download/" + archiveName,
								},
								{
									Name:               sumsName,
									BrowserDownloadURL: srv.URL + "/download/" + sumsName,
								},
							},
						})
					case "/download/" + sumsName:
						_, _ = w.Write(
							[]byte(
								strings.Repeat("0", sha256HexLength) + "  " + archiveName + "\n",
							),
						)
					case "/download/" + archiveName:
						_, _ = w.Write(archiveBytes)
					default:
						http.NotFound(w, r)
					}
				}),
			)
			defer srv.Close()

			err := installMirrors(
				t.Context(),
				srv.Client(),
				srv.URL,
				"",
				t.TempDir(),
				"linux",
				"amd64",
				[]ProviderMirror{mirror},
			)
			if !errors.Is(err, errChecksumMismatch) {
				t.Fatalf("got error %v, want %v", err, errChecksumMismatch)
			}
		},
	)

	t.Run(
		"fails on missing asset",
		func(t *testing.T) {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_ = json.NewEncoder(w).Encode(githubRelease{
						TagName: "v0.2.0",
						Assets:  []githubReleaseAsset{},
					})
				}),
			)
			defer srv.Close()

			err := installMirrors(
				t.Context(),
				srv.Client(),
				srv.URL,
				"",
				t.TempDir(),
				"linux",
				"amd64",
				[]ProviderMirror{mirror},
			)
			if !errors.Is(err, errMissingReleaseAsset) {
				t.Fatalf("got error %v, want %v", err, errMissingReleaseAsset)
			}
		},
	)
}

func TestWriteCLIConfig(t *testing.T) {
	t.Run(
		"writes plugin cache only when no mirrors exist",
		func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "tofurc.hcl")
			err := writeCLIConfig(configPath, "/tmp/cache", "", nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}

			content := string(raw)
			if !strings.Contains(content, `plugin_cache_dir = "/tmp/cache"`) {
				t.Fatalf("unexpected config: %s", content)
			}

			if strings.Contains(content, "provider_installation") {
				t.Fatalf("unexpected provider_installation block: %s", content)
			}
		},
	)

	t.Run(
		"writes filesystem_mirror and direct blocks when mirrors exist",
		func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "tofurc.hcl")
			mirrors := []ProviderMirror{
				{Source: "registry.opentofu.org/agoodkind/opadmin"},
			}
			err := writeCLIConfig(configPath, "/tmp/cache", "/tmp/mirrors", mirrors)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}

			content := string(raw)

			for _, want := range []string{
				`plugin_cache_dir = "/tmp/cache"`,
				`provider_installation {`,
				`filesystem_mirror {`,
				`path    = "/tmp/mirrors"`,
				`include = ["registry.opentofu.org/agoodkind/opadmin"]`,
				`exclude = ["registry.opentofu.org/agoodkind/opadmin"]`,
			} {
				if !strings.Contains(content, want) {
					t.Fatalf("config missing %q:\n%s", want, content)
				}
			}
		},
	)
}

func TestRun(t *testing.T) {
	mirror := ProviderMirror{
		Source:      "registry.opentofu.org/agoodkind/opadmin",
		Repository:  "agoodkind/onepassword-admin",
		AssetPrefix: "terraform-provider-opadmin",
	}
	archiveName := "terraform-provider-opadmin_1.0.0_linux_amd64.zip"
	sumsName := "terraform-provider-opadmin_1.0.0_SHA256SUMS"
	archiveBytes := []byte("zip-bytes")
	sum := sha256.Sum256(archiveBytes)
	validHash := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/agoodkind/onepassword-admin/releases/latest":
				_ = json.NewEncoder(w).Encode(githubRelease{
					TagName: "v1.0.0",
					Assets: []githubReleaseAsset{
						{
							Name:               archiveName,
							BrowserDownloadURL: srv.URL + "/download/" + archiveName,
						},
						{Name: sumsName, BrowserDownloadURL: srv.URL + "/download/" + sumsName},
					},
				})
			case "/download/" + sumsName:
				_, _ = w.Write([]byte(validHash + "  " + archiveName + "\n"))
			case "/download/" + archiveName:
				_, _ = w.Write(archiveBytes)
			default:
				http.NotFound(w, r)
			}
		}),
	)
	defer srv.Close()

	t.Run(
		"rejects a lock only for the exact mirror source",
		func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "app")
			writeTestFile(t, filepath.Join(workspace, "providers.tf"), `provider "opadmin" {}`)
			lock := filepath.Join(workspace, workspaceLockFilename)
			opts := Options{
				Directory:       root,
				ProviderMirrors: []ProviderMirror{mirror},
				APIBaseURL:      srv.URL,
				GOOS:            "linux",
				GOARCH:          "amd64",
				HTTPClient:      srv.Client(),
				TofuBinary:      writeFakeTofuScript(t, filepath.Join(root, "calls.log"), false),
			}

			writeTestFile(
				t,
				lock,
				`provider "registry.opentofu.org/other/opadmin" { version = "1.0.0" }`,
			)
			if err := Run(t.Context(), opts); err != nil {
				t.Fatalf("unrelated provider lock: %v", err)
			}

			writeTestFile(
				t,
				lock,
				`provider "registry.opentofu.org/agoodkind/opadmin" { version = "1.0.0" }`,
			)
			err := Run(t.Context(), opts)
			if !errors.Is(err, errLockedMirror) || !strings.Contains(err.Error(), mirror.Source) {
				t.Fatalf("expected a lock error for %s, got %v", mirror.Source, err)
			}
		},
	)

	t.Run(
		"runs init and validate with mirror config and cleans up on success",
		func(t *testing.T) {
			workspaceRoot := t.TempDir()
			wsOne := filepath.Join(workspaceRoot, "opentofu", "app")
			writeTestFile(t, filepath.Join(wsOne, "providers.tf"), `provider "opadmin" {}`)
			writeTestFile(
				t,
				filepath.Join(workspaceRoot, "opentofu", "modules", "m", "main.tf"),
				`provider "ignored" {}`,
			)

			recordFile := filepath.Join(t.TempDir(), "calls.log")
			fakeTofu := writeFakeTofuScript(t, recordFile, false)

			t.Setenv(githubWorkspaceEnv, workspaceRoot)

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			err := Run(
				t.Context(),
				Options{
					Directory:       "opentofu",
					Exclude:         []string{"modules"},
					ProviderMirrors: []ProviderMirror{mirror},
					APIBaseURL:      srv.URL,
					TofuBinary:      fakeTofu,
					GOOS:            "linux",
					GOARCH:          "amd64",
					Stdout:          &stdout,
					Stderr:          &stderr,
					HTTPClient:      srv.Client(),
				},
			)
			if err != nil {
				t.Fatalf("unexpected error: %v (stderr: %s)", err, stderr.String())
			}

			outStr := stdout.String()
			if !strings.Contains(outStr, "Validating app\n") ||
				!strings.Contains(outStr, "Validated 1 OpenTofu workspaces\n") {
				t.Fatalf("unexpected stdout: %q", outStr)
			}

			callsBytes, err := os.ReadFile(recordFile)
			if err != nil {
				t.Fatal(err)
			}

			calls := string(callsBytes)
			if !strings.Contains(calls, "init -backend=false -input=false -no-color") ||
				!strings.Contains(calls, "validate -no-color") ||
				!strings.Contains(calls, "MIRROR_OK") {
				t.Fatalf("unexpected fake tofu calls:\n%s", calls)
			}

			assertCleanedWorkspace(t, wsOne)
		},
	)

	t.Run(
		"cleans up .terraform artifacts when validate fails",
		func(t *testing.T) {
			workspaceRoot := t.TempDir()
			wsOne := filepath.Join(workspaceRoot, "app")
			writeTestFile(t, filepath.Join(wsOne, "providers.tf"), `provider "opadmin" {}`)

			recordFile := filepath.Join(t.TempDir(), "calls.log")
			fakeTofu := writeFakeTofuScript(t, recordFile, true)

			t.Setenv(githubWorkspaceEnv, "")

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			err := Run(
				t.Context(),
				Options{
					Directory:  workspaceRoot,
					TofuBinary: fakeTofu,
					Stdout:     &stdout,
					Stderr:     &stderr,
				},
			)
			if err == nil {
				t.Fatal("expected validate failure")
			}

			assertCleanedWorkspace(t, wsOne)
		},
	)
}

func TestRunRestoresDependencyLockFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{
		{"success", false},
		{"validation failure", true},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				root := t.TempDir()
				workspace := filepath.Join(root, "app")
				writeTestFile(t, filepath.Join(workspace, "providers.tf"), `provider "opadmin" {}`)
				lock := filepath.Join(workspace, workspaceLockFilename)
				const original = "# original dependency selection\n"
				writeTestFile(t, lock, original)

				fakeTofu := writeFakeTofuScript(t, filepath.Join(root, "calls.log"), tc.fail)
				err := Run(t.Context(), Options{Directory: root, TofuBinary: fakeTofu})
				if (err != nil) != tc.fail {
					t.Fatalf("validate workspace: %v, want failure = %v", err, tc.fail)
				}

				got, err := os.ReadFile(lock)
				if err != nil {
					t.Fatal(err)
				}

				if string(got) != original {
					t.Fatalf("dependency lock file = %q, want %q", got, original)
				}
			},
		)
	}
}

func writeFakeTofuScript(t *testing.T, recordFile string, failValidate bool) string {
	t.Helper()

	scriptPath := filepath.Join(t.TempDir(), "fake-tofu")
	failLine := "0"
	if failValidate {
		failLine = "1"
	}

	t.Setenv("RECORD_FILE", recordFile)
	t.Setenv("FAIL_VALIDATE", failLine)
	script, err := os.ReadFile("testdata/fake-tofu.sh")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(scriptPath, script, 0o700); err != nil {
		t.Fatal(err)
	}

	return scriptPath
}

func assertCleanedWorkspace(t *testing.T, workspaceDir string) {
	t.Helper()

	for _, name := range []string{workspaceDotDir, workspaceLockFilename} {
		if _, err := os.Stat(filepath.Join(workspaceDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed, stat err = %v", name, err)
		}
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
