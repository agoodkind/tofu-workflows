# How Terrakube maintenance checks and drains work

Two mechanisms protect critical infrastructure during OpenTofu deployments: native Terrakube Open Policy Agent (OPA) policy evaluation on every plan, and the manual `requires-maintenance` GitHub label. When an operation must take the deployment cluster offline outside Terrakube, the `tofu-workflows maintenance` CLI drains active Jobs, verifies recovery, and resumes dispatch.

## Native Terrakube OPA policy evaluation

After OpenTofu produces `plan.json`, Terrakube's in-runner OPA engine evaluates every policy set attached to that workspace before apply begins. Policy rules live in Git and run inside Terrakube rather than inside shell hooks.

Terrakube policy enforcement outcomes:

| Enforcement level | Terrakube status | Pull request behavior in `tofu-workflows` | Post-merge apply behavior |
| --- | --- | --- | --- |
| `advisory` | `completed` (warnings logged) | Reports plan diff normally | Applies automatically |
| `soft_mandatory` | `waitingApproval` | Settles preview immediately, posts `Policy Evaluation` output and a direct Terrakube approval link, and displays the maintenance banner | Waits in Terrakube until an authorized override team member selects Approve with an audit justification |
| `hard_mandatory` | `failed` | Fails the workspace check with policy output | Blocks apply without override |

For example, in an online store, updating a monitoring agent on a payment server passes `soft_mandatory` dependency checks automatically, while resizing memory on that payment server pauses in `waitingApproval` so an operator can drain active runs before approving.

## Manual GitHub label check

An operator can add the `requires-maintenance` label (configured via `TERRAKUBE_MAINTENANCE_LABEL`) to any pull request. During `tofu-workflows` plan previews, that label adds a maintenance banner above the workspace table and fails the `Plan` check until an operator removes the label.

## Offline operator drain commands

When maintenance stops Terrakube itself (such as a hypervisor reboot or offline cluster recovery), an operator controls the Kubernetes `terrakube-maintenance` admission ConfigMap from an independent machine with four subcommands:

- `tofu-workflows maintenance begin` records active Terrakube Jobs in `allowed`, transitions the gate from `draining` to `paused` once active Jobs exit, and probes admission with a dry-run Job to confirm new Jobs block.
- `tofu-workflows maintenance status` prints the active phase and active Job IDs.
- `tofu-workflows maintenance verify` checks node and core pod readiness, runs a `maintenance-canary` Job, and marks the gate `verified` after `TERRAKUBE_VERIFIED_CHANGE` matches the maintenance record.
- `tofu-workflows maintenance resume` clears ConfigMap `terrakube-maintenance` and deletes the local maintenance record file.
