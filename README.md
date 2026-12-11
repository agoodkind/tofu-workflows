# Tofu Workflows

`tofu-workflows` provides OpenTofu workspace validation and Terrakube deployment queue automation under a single command-line tool and two GitHub Actions composite actions.

## Validate workspaces with the composite action

The [workspace validation action](actions/tofu-validate/action.yml) installs the Go toolchain declared in [go.mod](go.mod) and runs `tofu-workflows workspace validate` across discovered OpenTofu workspaces.

```yaml
permissions:
  contents: read

jobs:
  validate:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v7
        with:
          persist-credentials: false
      - uses: agoodkind/tofu-workflows/actions/tofu-validate@REVIEWED_COMMIT_SHA
        with:
          directory: opentofu
          exclude: modules,hosts,sites
          provider-mirrors: |
            registry.tf.infra.goodkind.io/goodkind/pveguest=agoodkind/terraform-provider-pveguest
            registry.opentofu.org/agoodkind/opadmin=agoodkind/onepassword-admin
```

The validation action accepts four optional inputs.

Validation action inputs:

| Input | Default | Description |
| --- | --- | --- |
| `directory` | `opentofu` | Root directory to scan for OpenTofu workspaces |
| `exclude` | `modules,hosts,sites` | Comma-separated directory names to skip during workspace discovery |
| `provider-mirrors` | `''` | Newline- or comma-separated `<source>=<owner/repo>` provider mirror mappings |
| `github-token` | `${{ github.token }}` | GitHub token used to query provider release metadata and download assets |

## Queue deployments with the composite action

The [Terrakube queue action](actions/terrakube-queue/action.yml) installs the Go toolchain declared in [go.mod](go.mod) and runs `tofu-workflows queue submit` against a checked-out configuration repository. Caller jobs require `id-token: write` permission so the CLI can request a GitHub OIDC token for the `terrakube-deploy` audience.

```yaml
permissions:
  contents: read
  id-token: write

jobs:
  queue:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0
          persist-credentials: false
      - uses: agoodkind/tofu-workflows/actions/terrakube-queue@REVIEWED_COMMIT_SHA
        with:
          path: '.'
```

The queue action accepts two optional inputs.

Queue action inputs:

| Input | Default | Description |
| --- | --- | --- |
| `commit` | `''` | Target commit SHA for manual `workflow_dispatch` runs |
| `path` | `.` | Checkout path relative to `GITHUB_WORKSPACE` or an absolute path |

## Workspace commands

`tofu-workflows workspace validate` scans a root directory for subdirectories containing top-level `provider` blocks, downloads and SHA-256 verifies any configured GitHub provider releases into a temporary filesystem mirror, runs `tofu init -backend=false -input=false -no-color` and `tofu validate -no-color`, and removes `.terraform` and `.terraform.lock.hcl` after each workspace finishes.

The command reads flags and environment variables for discovery and mirror setup.

Workspace validate options:

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `--directory` | `TOFU_VALIDATE_DIRECTORY` | `opentofu` | Root directory to scan for OpenTofu workspaces |
| `--exclude` | `TOFU_VALIDATE_EXCLUDE` | `modules,hosts,sites` | Comma-separated directory names to skip during discovery |
| `--provider-mirror` | `TOFU_VALIDATE_PROVIDER_MIRRORS` | `''` | Repeatable `<source>=<owner/repo>` mapping combined with the environment variable |

The command reads `GH_TOKEN` before `GITHUB_TOKEN` when authenticating GitHub release API requests, and resolves relative `--directory` paths against `GITHUB_WORKSPACE` when `GITHUB_WORKSPACE` is set.

## Queue commands

`tofu-workflows queue` reads reviewed deployment enrollments from `.github/terrakube/enrollments.json` on `origin/main` and submits Terrakube jobs in Git first-parent merge order.

The `queue` command exposes four verb subcommands for GitHub Actions workflows and local tooling.

Available queue commands:

| Command | Arguments | Behavior |
| --- | --- | --- |
| `tofu-workflows queue deploy` | `<deployment> <checkout>` | Advances the promotion branch for one enrolled workspace in merge order and waits for each Terrakube job to finish |
| `tofu-workflows queue matrix` | `<checkout> <deploy\|preview>` | Prints enrolled workspace targets as JSON, filtering to enabled targets for `deploy` and including disabled targets for `preview` |
| `tofu-workflows queue affected` | `<checkout> <root> <base> <head>` | Prints `true` when commits between `base` and `head` change `<root>`, its `shared_inputs`, local OpenTofu modules, or referenced files |
| `tofu-workflows queue submit` | `[<checkout> <base> <head>]` | Queues Terrakube commit jobs in first-parent merge order for affected enabled targets with a `workspace_id`, skipping commits that already have a matching job |

When `tofu-workflows queue submit` runs without positional arguments, it reads the checkout directory from `TERRAKUBE_CHECKOUT_PATH` and `GITHUB_WORKSPACE`, and determines the commit range from the GitHub Actions event:

1. On `push` events, it reads `before` and `after` from `GITHUB_EVENT_PATH`, using `GITHUB_SHA` when `after` is empty and comparing `after` against its first parent when `before` is empty or all zeros.
2. On `workflow_dispatch` events, it reads `TERRAKUBE_TARGET_COMMIT`, `inputs.commit` in `GITHUB_EVENT_PATH`, or `GITHUB_SHA`, and compares that commit against its first parent.

`tofu-workflows queue submit` reads the repository name from `PROMOTION_GITHUB_REPOSITORY` or `GITHUB_REPOSITORY`, and reads `TERRAKUBE_API_URL`, `TERRAKUBE_ORGANIZATION_ID`, and `TERRAKUBE_TEMPLATE_ID` from environment variables before falling back to the `terrakube` block in `.github/terrakube/enrollments.json`. Promotion-branch deployments with `tofu-workflows queue deploy <deployment> <checkout>` also read `PROMOTION_ENVIRONMENT`, `PROMOTION_GITHUB_TOKEN`, `TERRAKUBE_BASELINE_SHA`, and `TERRAKUBE_WORKSPACE_ID`.

## Terrakube executor image

The [Terrakube executor image definition](Dockerfile.terrakube) extends `azbuilder/executor:2.34.3` with `tofu`, `gh`, and `op` and publishes to `ghcr.io/agoodkind/tofu-workflows-terrakube-executor`.
