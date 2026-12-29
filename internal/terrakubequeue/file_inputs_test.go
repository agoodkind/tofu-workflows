package terrakubequeue

import (
	"slices"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
)

func parseTestHCLFiles(t *testing.T, files map[string]string) []*hcl.File {
	t.Helper()

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}

	slices.Sort(names)

	parser := hclparse.NewParser()

	parsed := make([]*hcl.File, 0, len(names))
	for _, name := range names {
		var file *hcl.File
		var diag hcl.Diagnostics
		if len(name) >= len(jsonExtension) && name[len(name)-len(jsonExtension):] == jsonExtension {
			file, diag = parser.ParseJSON([]byte(files[name]), name)
		} else {
			file, diag = parser.ParseHCL([]byte(files[name]), name)
		}

		if diag.HasErrors() {
			t.Fatalf("parse %s: %v", name, diag)
		}

		parsed = append(parsed, file)
	}

	return parsed
}

func TestModuleFileInputs(t *testing.T) {
	const (
		tokensDir = "opentofu/shared/cloudflare-tokens"
		qaDir     = "opentofu/qa"
	)

	cases := []struct {
		name  string
		dir   string
		root  string
		files map[string]string
		want  []string
	}{
		{
			name: "direct fileset resolves to glob without base prefix",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"main.tf": `locals {
  token_files = fileset("${path.module}/../..", "*/**/cloudflare-token.json")
}`,
			},
			want: []string{"opentofu/*/**/cloudflare-token.json"},
		},
		{
			name: "direct fileset with inline for and file template does not emit base prefix",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"main.tf": `locals {
  tokens = {
    for rel_path in fileset("${path.module}/../..", "*/**/cloudflare-token.json") :
    rel_path => jsondecode(file("${path.module}/../../${rel_path}"))
  }
}`,
			},
			want: []string{"opentofu/*/**/cloudflare-token.json"},
		},
		{
			name: "cross-file locals with template root and file format",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"tokens.tf": `locals {
  service_token_root = "${path.module}/../.."
  service_token_glob = "*/**/cloudflare-token.json"
  path_format        = "%s/%s"
}`,
				"wiring.tf": `locals {
  service_token_files = fileset(local.service_token_root, local.service_token_glob)
  service_tokens = {
    for rel_path in local.service_token_files :
    rel_path => jsondecode(file(format(local.path_format, local.service_token_root, rel_path)))
  }
}`,
			},
			want: []string{"opentofu/*/**/cloudflare-token.json"},
		},
		{
			name: "cross-file locals with format root and file format",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"tokens.tf": `locals {
  service_token_root_rel = "../.."
  service_token_glob     = "*/**/cloudflare-token.json"
  path_format            = "%s/%s"
}`,
				"wiring.tf": `locals {
  service_token_root  = format(local.path_format, path.module, local.service_token_root_rel)
  service_token_files = fileset(local.service_token_root, local.service_token_glob)
  service_tokens = {
    for rel_path in local.service_token_files :
    rel_path => jsondecode(file(format(local.path_format, local.service_token_root, rel_path)))
  }
}`,
			},
			want: []string{"opentofu/*/**/cloudflare-token.json"},
		},
		{
			name: "sort and tolist around fileset local do not emit base prefix",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"tokens.tf": `locals {
  access_root_relative = "../.."
  access_manifest_glob = "*/**/seaweedfs-collingwood.yaml"
  path_join_format     = "%s/%s"
}`,
				"wiring.tf": `locals {
  access_root  = format(local.path_join_format, path.module, local.access_root_relative)
  access_files = fileset(local.access_root, local.access_manifest_glob)
  access_manifests = [
    for rel_path in sort(tolist(local.access_files)) :
    yamldecode(file(format(local.path_join_format, local.access_root, rel_path)))
  ]
}`,
			},
			want: []string{"opentofu/*/**/seaweedfs-collingwood.yaml"},
		},
		{
			name: "fileset root also used for static extra file emits both without bare base",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"tokens.tf": `locals {
  service_token_root = "${path.module}/../.."
  service_token_glob = "*/**/cloudflare-token.json"
}`,
				"wiring.tf": `locals {
  service_token_files = fileset(local.service_token_root, local.service_token_glob)
  extra               = file("${local.service_token_root}/extra.json")
}`,
			},
			want: []string{"opentofu/*/**/cloudflare-token.json", "opentofu/extra.json"},
		},
		{
			name: "fileset root used with dynamic variable in file falls back to base prefix",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"tokens.tf": `locals {
  service_token_root = "${path.module}/../.."
  service_token_glob = "*/**/cloudflare-token.json"
}`,
				"wiring.tf": `locals {
  service_token_files = fileset(local.service_token_root, local.service_token_glob)
  dynamic_file        = file(format("%s/%s", local.service_token_root, var.extra_path))
}`,
			},
			want: []string{"opentofu", "opentofu/*/**/cloudflare-token.json"},
		},
		{
			name: "dynamic fileset pattern falls back to base directory prefix",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"main.tf": `locals {
  token_files = fileset("${path.module}/../..", var.pattern)
}`,
			},
			want: []string{"opentofu"},
		},
		{
			name: "dynamic fileset pattern with local format root falls back to base prefix",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"tokens.tf": `locals {
  service_token_root_rel = "../.."
  path_format            = "%s/%s"
}`,
				"wiring.tf": `locals {
  service_token_root  = format(local.path_format, path.module, local.service_token_root_rel)
  service_token_files = fileset(local.service_token_root, var.pattern)
}`,
			},
			want: []string{"opentofu"},
		},
		{
			name: "parent traversal in fileset pattern falls back to base prefix",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"main.tf": `locals {
  token_files = fileset("${path.module}/../..", "../outside/*.json")
}`,
			},
			want: []string{"opentofu"},
		},
		{
			name: "workspace-relative fileset resolves against workspace root",
			dir:  qaDir,
			root: qaDir,
			files: map[string]string{
				"main.tf": `locals {
  configs = fileset("configs", "*.yaml")
}`,
			},
			want: []string{"opentofu/qa/configs/*.yaml"},
		},
		{
			name: "repo-root module fileset joins cleanly without dot prefix",
			dir:  repoRootPath,
			root: repoRootPath,
			files: map[string]string{
				"main.tf": `locals {
  configs = fileset(path.module, "*/**/cloudflare-token.json")
}`,
			},
			want: []string{"*/**/cloudflare-token.json"},
		},
		{
			name: "file templatefile fileexists and partial template paths preserved",
			dir:  qaDir,
			root: qaDir,
			files: map[string]string{
				"main.tf": `locals {
  service  = file("${path.module}/../modules/docker-guest/files/ndppd.service")
  config   = templatefile("${path.module}/../modules/docker-guest/files/ndppd.conf.tftpl", {})
  present  = fileexists("local-flag")
  dynamic  = "${path.module}/../templates/${var.name}.tftpl"
}`,
			},
			want: []string{
				"opentofu/modules/docker-guest/files/ndppd.conf.tftpl",
				"opentofu/modules/docker-guest/files/ndppd.service",
				"opentofu/qa/local-flag",
				"opentofu/templates",
			},
		},
		{
			name: "circular local definitions terminate safely",
			dir:  tokensDir,
			root: tokensDir,
			files: map[string]string{
				"main.tf": `locals {
  first  = local.second
  second = local.first
  files  = fileset(local.first, "*.json")
}`,
			},
			want: []string{tokensDir},
		},
		{
			name: "dynamic format path under files resolves to files prefix",
			dir:  qaDir,
			root: qaDir,
			files: map[string]string{
				"storage.tf": `locals {
  storage_unit_file_format = "%s/files/%s"
}
resource "pveguest_file" "unit" {
  content = file(format(local.storage_unit_file_format, path.module, each.value))
}`,
			},
			want: []string{"opentofu/qa/files"},
		},
		{
			name: "opaque dynamic file call falls back to module directory",
			dir:  qaDir,
			root: qaDir,
			files: map[string]string{
				"storage.tf": `resource "pveguest_file" "unit" {
  content = file(each.value.source_file)
}`,
			},
			want: []string{qaDir},
		},
		{
			name: "json module file falls back to repository root",
			dir:  qaDir,
			root: qaDir,
			files: map[string]string{
				"main.tf.json": `{"locals":{"x":"y"}}`,
			},
			want: []string{repoRootPath},
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				parsed := parseTestHCLFiles(t, tc.files)
				got := moduleFileInputs(parsed, tc.dir, tc.root)
				if !slices.Equal(got, tc.want) {
					t.Fatalf("moduleFileInputs() = %#v, want %#v", got, tc.want)
				}
			},
		)
	}
}
