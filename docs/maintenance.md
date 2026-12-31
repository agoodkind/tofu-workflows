# How Terrakube maintenance checks work

Two independent checks decide whether a change requires operator maintenance. One check inspects the structured OpenTofu plan inside Terrakube, and the other checks for a manual label on GitHub.

## Automatic plan check

After OpenTofu builds a plan, Terrakube converts that plan into JSON and sends it to `tofu-workflows maintenance inspect`. The inspector treats unknown changes inside protected workspaces as unsafe and allows only changes it can prove are safe.

```mermaid
flowchart TD
    Start["Saved OpenTofu plan (JSON)"] --> Protected{"Workspace in protected list?"}
    Protected -->|No| Allow["Allow"]
    Protected -->|Yes| Valid{"Valid non-errored JSON plan?"}
    Valid -->|No| Fail["Fail check"]
    Valid -->|Yes| Loop["Check each resource change"]
    Loop --> DataNoop{"Data source or no-op?"}
    DataNoop -->|Yes| Skip1["Skip"]
    DataNoop -->|No| Scoped{"Per-workspace entry for unprotected workspace in secrets-config or terrakube-workspaces?"}
    Scoped -->|Yes| SkipScoped["Skip"]
    Scoped -->|No| Download{"In-place pveguest_download update?"}
    Download -->|Yes| Skip2["Skip"]
    Download -->|No| IsVM{"Proxmox VM resource?"}
    IsVM -->|No| FlagRole["Flag with workspace role"]
    IsVM -->|Yes| KnownVM{"VM ID in protected guest map?"}
    KnownVM -->|No| FlagUnknown["Flag to verify VM"]
    KnownVM -->|Yes| TagsOnly{"In-place tags-only update?"}
    TagsOnly -->|Yes| Skip3["Skip"]
    TagsOnly -->|No| MemoryChange{"In-place memory update?"}
    MemoryChange -->|Yes| FlagRestart["Flag for restart risk"]
    MemoryChange -->|No| FlagVM["Flag to verify VM"]
```

The inspector first checks whether the current workspace matches the configured protected list. When a workspace does not appear on that list, the inspector exits cleanly without flagging any resource.

Protected workspaces and the infrastructure they control:

| Workspace | Protected role |
| --- | --- |
| `vp6670` | Infrastructure hypervisor |
| `vp6670-infra` | Infrastructure virtual machines |
| `proxmox-access-vp6670` | Hypervisor access |
| `kubernetes-infra-collingwood` | Infrastructure cluster |
| `secrets-service` | OpenBao |
| `secrets-config` | Workspace credentials |
| `terrakube-service` | Terrakube and its database |
| `terrakube-workspaces` | Terrakube scheduling |

For any protected workspace, the inspector parses the JSON plan and rejects malformed or errored input so a broken plan cannot bypass the check. It then applies one rule to each planned resource change.

Per-resource classification rules inside a protected workspace:

| Planned change | Inspector decision | Reason |
| --- | --- | --- |
| Read-only data lookup or `no-op` resource | Skip | OpenTofu does not change live infrastructure. |
| Per-workspace credential or workspace entry for an unprotected workspace inside `secrets-config` or `terrakube-workspaces` | Skip | Adding or updating an ordinary workspace cannot interrupt Terrakube or active runs. |
| In-place update on `pveguest_download` | Skip | Routine file downloads on the guest do not stop the VM. |
| In-place update on VM `129`, `130`, or `131` that changes only `tags` | Skip | Proxmox updates VM tags without restarting the guest. |
| In-place update on VM `129`, `130`, or `131` that changes `memory` | Flag | Proxmox can restart that VM to apply the new memory size. |
| Any other change to a Proxmox VM, or a VM ID missing from the guest map | Flag | The inspector requires an operator to verify VM power, placement, and networking. |
| Any other create, update, replace, or delete inside a protected workspace | Flag | The change can interrupt the service that the workspace owns. |

When the inspector flags at least one resource, it prints each affected resource, identifies the dependent service, and prints the operator maintenance steps. The pull request comment renderer also places a top-level maintenance banner above the workspace table whenever any workspace prints those notices. The inspector exit code depends on the configured mode.

Mode behavior when the inspector flags a resource:

| Mode | Exit code | Effect on Terrakube |
| --- | ---: | --- |
| `report` | `0` | Terrakube prints the warning in the plan output and PR comment without stopping the run. |
| `enforce` | `1` | Terrakube fails the plan step before saving the plan for apply. |

## Manual GitHub label check

An operator can also add the `requires-maintenance` label to any pull request. During the GitHub plan job, `tofu-workflows` checks for that label, places a maintenance banner above the workspace table, marks the PR comment heading, and fails the `Plan` status check until an operator removes the label. Removing that label does not disable the automatic check when the organization runs in `enforce` mode.

## Review a false positive

After reviewing every affected workspace, the repository owner can add `maintenance-false-positive` to request a new plan. Terrakube prints maintenance warnings and continues. Destruction checks and `requires-maintenance` still block the pull request.

Keep the label on merged pull requests. Search GitHub for `is:pr is:merged label:maintenance-false-positive` to count those pull requests. Each pull request counts once, even when several workspaces report warnings.

Remove the label to restore enforcement. After a push, remove and reapply the label only after reviewing the new plan. Apply checks the exact merge, the owner's label event before merge, and a successful report plan for each workspace at the final pull request commit. The exception covers all changes in each qualifying workspace, including drift that Terrakube detects during apply.

To enable this option, configure separate report templates for preview and apply. Pass `TERRAKUBE_REVIEWED_PLAN_TEMPLATE_ID` to the preview workflow, and pass both `TERRAKUBE_REVIEWED_PLAN_TEMPLATE_ID` and `TERRAKUBE_REVIEWED_APPLY_TEMPLATE_ID` to the apply queue. Keep the workspace default template in enforce mode.
