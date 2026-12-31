# How Terrakube maintenance checks work

Two independent checks decide whether a change requires operator maintenance. One check inspects the structured OpenTofu plan inside Terrakube, and the other checks for a manual label on GitHub.

## Automatic plan check

After OpenTofu builds a plan, Terrakube converts that plan into JSON and sends it to `tofu-workflows maintenance inspect`. The inspector treats unknown changes inside protected workspaces as unsafe and allows only changes it can prove are safe.

```text
Saved OpenTofu plan (JSON)
  |
  +-- Workspace outside protected list? ------------> Allow
  |
  +-- Invalid or errored JSON plan? ----------------> Fail check
  |
  +-- Check each resource change:
        |
        +-- Data source or unchanged resource? -----> Skip
        |
        +-- In-place pveguest_download update? -----> Skip
        |
        +-- Proxmox VM resource?
        |     |
        |     +-- In-place tags-only update? -------> Skip
        |     +-- In-place memory update? ----------> Flag (restart risk)
        |     +-- Any other change or unknown ID? --> Flag (verify VM)
        |
        +-- Any other resource change? -------------> Flag (workspace role)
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
| In-place update on `pveguest_download` | Skip | Routine file downloads on the guest do not stop the VM. |
| In-place update on VM `129`, `130`, or `131` that changes only `tags` | Skip | Proxmox updates VM tags without restarting the guest. |
| In-place update on VM `129`, `130`, or `131` that changes `memory` | Flag | Proxmox can restart that VM to apply the new memory size. |
| Any other change to a Proxmox VM, or a VM ID missing from the guest map | Flag | The inspector requires an operator to verify VM power, placement, and networking. |
| Any other create, update, replace, or delete inside a protected workspace | Flag | The change can interrupt the service that the workspace owns. |

When the inspector flags at least one resource, it prints each affected resource, identifies the dependent service, and prints the operator maintenance steps. Its exit code depends on the configured mode.

Mode behavior when the inspector flags a resource:

| Mode | Exit code | Effect on Terrakube |
| --- | ---: | --- |
| `report` | `0` | Terrakube prints the warning in the plan output and PR comment without stopping the run. |
| `enforce` | `1` | Terrakube fails the plan step before saving the plan for apply. |

## Manual GitHub label check

An operator can also add the `requires-maintenance` label to any pull request. During the GitHub plan job, `tofu-workflows` checks for that label, marks the PR comment heading as requiring operator maintenance, and fails the `Plan` status check until an operator removes the label. Removing that label does not disable the automatic check once the organization switches from `report` to `enforce`.
