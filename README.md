# Tofu Workflows

`tofu-workflows` provides OpenTofu workspace validation, Terrakube deployment queue automation, and release manifest updates through a single command-line tool and GitHub Actions composite actions.

The [setup action](actions/setup-tofu-workflows/action.yml) installs the latest stable CLI release for Linux or macOS on x64 or Arm64 with the [go-makefile installer](https://github.com/agoodkind/go-makefile/blob/main/docs/installer/overview.md). The installer verifies the archive checksum and Sigstore bundle, and the action caches the installed binary by release tag, operating system, and architecture. Pinning a consumer action revision does not pin the installer or CLI.

## Validate workspaces with the composite action

The [workspace validation action](actions/tofu-validate/action.yml) runs `tofu-workflows workspace validate` across discovered OpenTofu workspaces.

```yaml
permissions:
  contents: read

jobs:
  validate:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0
          persist-credentials: false
      - uses: agoodkind/tofu-workflows/actions/tofu-validate@REVIEWED_COMMIT_SHA
        with:
          directory: opentofu
          exclude: modules,hosts,sites
          provider-mirrors: |
            registry.tf.infra.goodkind.io/goodkind/pveguest=agoodkind/terraform-provider-pveguest
            registry.opentofu.org/agoodkind/opadmin=agoodkind/onepassword-admin
```

The validation action accepts six optional inputs.

Validation action inputs:

| Input | Default | Description |
| --- | --- | --- |
| `directory` | `opentofu` | Root directory to scan for OpenTofu workspaces |
| `exclude` | `modules,hosts,sites` | Comma-separated directory names to skip during workspace discovery |
| `provider-mirrors` | `''` | Newline- or comma-separated `<source>=<owner/repo>` provider mirror mappings |
| `github-token` | `${{ github.token }}` | GitHub token used to query provider release metadata and download assets |
| `style` | `'true'` | Run declarative OpenTofu style checks on changed files before workspace validation |
| `base-ref` | `''` | Git base ref used to scope style checks; defaults to `origin/<github.base_ref>` on pull requests |

## Queue deployments with the composite action

The [Terrakube queue action](actions/terrakube-queue/action.yml) runs `tofu-workflows queue submit` against a checked-out configuration repository. Caller jobs require `id-token: write` permission so the CLI can request a GitHub OIDC token for the `terrakube-deploy` audience.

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

Use these inputs to configure the queue.

| Input | Default | Description |
| --- | --- | --- |
| `path` | `.` | Checkout path relative to `GITHUB_WORKSPACE` or an absolute path |
| `comment-pr` | `'false'` | Wait for submitted apply jobs and post results on merged pull requests |
| `github-token` | `${{ github.token }}` | GitHub token used to look up merged pull requests and update comments |
| `release-reporting` | `'false'` | Report each changed release manifest on the application commit. |
| `reporting-app-id` | Unset | Supply the reporting App ID when enabling release reporting. |
| `reporting-private-key` | Unset | Supply the reporting App key from an environment secret. |

Install a GitHub App with write access to Checks and Deployments on the enrolled application repositories. Restrict the reporting credentials to the configuration repository's main branch. The CLI mints a repository-scoped installation token on demand when a release manifest changes.

When a release manifest changes, the queue reads its `commit` and reports the workspace result in the enrolled application repository. Set `environment` to the GitHub environment name or omit it to use the workspace name. Reporting errors fail the queue command after it processes the applies. They do not retry a deployment.

## Plan pull requests with the composite action

The [Terrakube plan action](actions/terrakube-plan/action.yml) runs `tofu-workflows queue plan` and updates the plan comment on each pull request. Caller jobs require `id-token: write` permission for the `terrakube-plan` OIDC audience and `pull-requests: write` permission to update the sticky plan comment. Each run claims the comment when it starts. Configure a concurrency group to cancel the previous run for that pull request.

Set `plan-checks: 'true'` and grant `checks: write` permission to publish one GitHub Check Run (`Plan / <workspace>`) per affected workspace with its plan diff in the Checks tab while keeping the sticky pull request comment as a compact summary table linking to each Check Run and Terrakube run.

```yaml
permissions:
  contents: read
  id-token: write
  pull-requests: write

concurrency:
  group: terrakube-plan-${{ github.event.pull_request.number }}
  cancel-in-progress: true

jobs:
  plan:
    runs-on: ubuntu-24.04
    steps:
      - uses: agoodkind/tofu-workflows/actions/terrakube-plan@REVIEWED_COMMIT_SHA
```

The action posts a preparation message before it checks out the pull request history and sets up the CLI. The summary table shows each workspace's status, change counts, and run link. Expand a workspace below the table to review field changes or failure details. If the commit affects zero enrolled workspaces, the action reports that result in the plan comment.

When the plan exceeds one comment, follow the link at the bottom to read the next part. Each rerun updates the existing comments and removes any parts the new plan no longer needs.

| Input | Default | Description |
| --- | --- | --- |
| `path` | `.` | Checkout path relative to `GITHUB_WORKSPACE` |
| `github-token` | `${{ github.token }}` | GitHub token used to read and update pull request comments |

## Publish from an application repository

Call the [publication action](actions/terrakube-publish/action.yml) after the application publishes its images and charts. The caller supplies a JSON object with the image digests. The action reads the configuration repository on main and updates direct deployments for the calling repository and commit.

Use a GitHub App with permission to write contents in the configuration repository. Restrict the caller's release environment to main.

```yaml
jobs:
  publish:
    needs: images
    environment: image-updates
    runs-on: ubuntu-24.04
    permissions: {}
    steps:
      - uses: agoodkind/tofu-workflows/actions/terrakube-publish@main
        with:
          repository: configs
          app-id: ${{ vars.CONFIGS_IMAGE_UPDATER_APP_ID }}
          private-key: ${{ secrets.CONFIGS_IMAGE_UPDATER_PRIVATE_KEY }}
          digests: ${{ needs.images.outputs.digests }}
```

## Update release manifests with the composite action

The [Terrakube release action](actions/terrakube-release/action.yml) runs `tofu-workflows release update` against a checked-out configuration repository. It reads `.github/terrakube/enrollments.json` from `origin/<branch>`, matches enabled deployments for `source-repository` that configure `release_manifest` and `release_mode`, and updates each manifest through the GitHub API either directly on `<branch>` or via a `release/<deployment>` pull request.

```yaml
permissions:
  contents: write
  pull-requests: write

jobs:
  release:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v7
        with:
          persist-credentials: false
      - uses: agoodkind/tofu-workflows/actions/terrakube-release@REVIEWED_COMMIT_SHA
        with:
          github-token: ${{ steps.app-token.outputs.token }}
          source-repository: owner/app
          commit: ${{ github.event.client_payload.commit }}
          digests: ${{ toJSON(github.event.client_payload.digests) }}
```

Release action inputs:

| Input | Default | Description |
| --- | --- | --- |
| `github-token` | (required) | GitHub token with contents and pull-requests permissions for the target repository |
| `source-repository` | (required) | Source application repository in `owner/repo` form |
| `commit` | (required) | Full 40-character lowercase hexadecimal source commit SHA |
| `digests` | (required) | JSON object mapping lowercase snake_case digest keys to `sha256:<64 hex>` values |
| `repository` | `${{ github.repository }}` | Target configuration repository in `owner/repo` form |
| `branch` | `main` | Target branch in the configuration repository |
| `directory` | `.` | Checkout path relative to `GITHUB_WORKSPACE` or an absolute path |

## Workspace commands

`tofu-workflows workspace validate` scans a root directory for subdirectories containing top-level `provider` blocks, downloads and SHA-256 verifies any configured GitHub provider releases into a temporary filesystem mirror, runs `tofu init -backend=false -input=false -no-color` and `tofu validate -no-color`, and removes `.terraform` and `.terraform.lock.hcl` after each workspace finishes.

The command reads flags and environment variables for discovery and mirror setup.

Workspace validate options:

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `--directory` | `TOFU_VALIDATE_DIRECTORY` | `opentofu` | Root directory to scan for OpenTofu workspaces |
| `--exclude` | `TOFU_VALIDATE_EXCLUDE` | `modules,hosts,sites` | Comma-separated directory names to skip during discovery |
| `--provider-mirror` | `TOFU_VALIDATE_PROVIDER_MIRRORS` | `''` | Repeatable `<source>=<owner/repo>` mapping combined with the environment variable |
| `--style` | `TOFU_VALIDATE_STYLE` | `true` | Run declarative style checks when a base ref is configured |
| `--base-ref` | `TOFU_VALIDATE_BASE_REF` | `''` | Git base ref used to scope style checks; defaults to `origin/$GITHUB_BASE_REF` when `GITHUB_BASE_REF` is set |

The command reads `GH_TOKEN` before `GITHUB_TOKEN` when authenticating GitHub release API requests, and resolves relative `--directory` paths against `GITHUB_WORKSPACE` when `GITHUB_WORKSPACE` is set.

`tofu-workflows workspace style` checks OpenTofu files against declarative style rules without running `tofu init` or `tofu validate`. Pass `--directory`, `--exclude`, and optionally `--base-ref` to check only added or modified lines relative to a Git ref.

## Queue commands

For each commit on main, `queue submit` compares its enrollment file with its first parent's file. Enabling a workspace starts an apply even when the workspace files did not change. For other workspaces, the queue checks the roots and shared inputs from that commit. Current main supplies the API settings and must still enable the same workspace ID at the same root.

Within a workspace or local module directory, edits to OpenTofu files (`.tf`, `.tf.json`, `.tofu`, `.tofu.json`, `.tfvars`, `.tfvars.json`, and `.terraform.lock.hcl`) always select that workspace. Non-OpenTofu files select a workspace only when its configuration references them through file functions, rooted path expressions, `shared_inputs`, or an unresolved dynamic file path inside that module.

The `queue` command exposes five verb subcommands for GitHub Actions workflows and local tooling.

Available queue commands:

| Command | Arguments | Behavior |
| --- | --- | --- |
| `tofu-workflows queue deploy` | `<deployment> <checkout>` | Advances the promotion branch for one enrolled workspace in merge order and waits for each Terrakube job to finish |
| `tofu-workflows queue matrix` | `<checkout> <deploy\|preview>` | Prints enrolled workspace targets as JSON, filtering to enabled targets for `deploy` and including disabled targets for `preview` |
| `tofu-workflows queue affected` | `<checkout> <root> <base> <head>` | Prints `true` when commits between `base` and `head` change `<root>`, its `shared_inputs`, local OpenTofu modules, or referenced files |
| `tofu-workflows queue submit` | `[<checkout> <base> <head>]` | Queues Terrakube commit jobs in first-parent merge order for affected enabled targets with a `workspace_id`, skipping commits that already have a matching job, and optionally posts post-merge apply comments when `--comment-pr` or `TERRAKUBE_COMMENT_PR=true` is set |
| `tofu-workflows queue plan` | `[<checkout> <base> <head> <branch> <pr-number>]` | Cancels superseded active pull request plan jobs, runs plan-only jobs for affected enabled workspaces, and updates a sticky pull request comment |

The queue action accepts only push events. It compares the event's before and after commits in first-parent order. The queue reuses active and successful jobs for the same workspace and commit.

When an apply reports a failed state write, the infrastructure may already have changed. Compare remote state with the live resources before rerunning the original push workflow. With `comment-pr` enabled, the queue identifies the affected workspace in the Actions error annotation and the apply report. It includes the HTTP status when OpenTofu reports one and links to the run when a dashboard URL is configured.

When `tofu-workflows queue plan` runs without positional arguments, it reads the checkout directory from `TERRAKUBE_CHECKOUT_PATH` and `GITHUB_WORKSPACE` and reads `pull_request.number`, `pull_request.base.sha`, `pull_request.head.sha`, and `pull_request.head.ref` from `GITHUB_EVENT_PATH` on `pull_request` events.

`tofu-workflows queue submit` and `tofu-workflows queue plan` read the repository name from `PROMOTION_GITHUB_REPOSITORY` or `GITHUB_REPOSITORY`, and read `TERRAKUBE_API_URL`, `TERRAKUBE_ORGANIZATION_ID`, `TERRAKUBE_TEMPLATE_ID`, `TERRAKUBE_PLAN_TEMPLATE_ID`, and `TERRAKUBE_DASHBOARD_URL` from environment variables before falling back to the `terrakube` block in `.github/terrakube/enrollments.json`. Promotion-branch deployments with `tofu-workflows queue deploy <deployment> <checkout>` also read `PROMOTION_ENVIRONMENT`, `PROMOTION_GITHUB_TOKEN`, `TERRAKUBE_BASELINE_SHA`, and `TERRAKUBE_WORKSPACE_ID`.

## Release commands

`tofu-workflows release update` reads reviewed enrollments from `.github/terrakube/enrollments.json` on `origin/<branch>`, validates the source commit and digest map, renders indented JSON, and updates each matching enabled deployment's `release_manifest` via the GitHub API. Deployments with `release_mode` set to `direct` update `<branch>` directly; deployments set to `pull-request` update `release/<deployment>` and open or reuse a pull request into `<branch>`.

Release update options:

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `--source-repository` | `TERRAKUBE_RELEASE_SOURCE_REPOSITORY` | `''` | Source application repository in `owner/repo` form |
| `--commit` | `TERRAKUBE_RELEASE_COMMIT` | `''` | Full 40-character lowercase hexadecimal source commit SHA |
| `--digests` | `TERRAKUBE_RELEASE_DIGESTS` | `''` | JSON object mapping lowercase snake_case digest keys to `sha256:<64 hex>` values |
| `--repository` | `TERRAKUBE_RELEASE_REPOSITORY` | `GITHUB_REPOSITORY` | Target configuration repository in `owner/repo` form |
| `--branch` | `TERRAKUBE_RELEASE_BRANCH` | `main` | Target branch in the configuration repository |
| `--directory` | `TERRAKUBE_RELEASE_DIRECTORY` | `.` | Checkout directory resolved against `GITHUB_WORKSPACE` when relative |

The command authenticates GitHub API requests using `GITHUB_TOKEN` or `GH_TOKEN`, and supports `GITHUB_API_URL` for custom API endpoints.

## Terrakube executor image

The [Terrakube executor image definition](Dockerfile.terrakube) extends `azbuilder/executor:2.34.3` with `tofu`, `gh`, and `op` and publishes to `ghcr.io/agoodkind/tofu-workflows-terrakube-executor`.

The executor uses its internal API client URL for OpenTofu HTTP state reads and writes. These requests use the existing workspace token. Operators can open state history links with the public API URL. The image build checks both paths against the packaged Terrakube classes.

## Maintenance checks

Read [How Terrakube maintenance checks work](docs/maintenance.md) for the automatic plan inspection rules and the manual GitHub label check.
