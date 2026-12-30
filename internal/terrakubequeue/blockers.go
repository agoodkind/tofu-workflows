package terrakubequeue

import (
	"context"
	"fmt"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

// Trace missing applies without submitting work or changing the gate.
func (service Service) blockingReason(
	ctx context.Context,
	gate *dependencyGate,
	target Target,
	sha string,
	failed reconcile.Job,
	seen map[string]bool,
) string {
	if failed.ID != "" {
		link := formatRunURL(
			gate.cfg.dashboardURL,
			gate.cfg.organization,
			target.WorkspaceID,
			failed.ID,
		)

		return fmt.Sprintf(
			"%s. Run #%s %s at %s. Inspect %s before queuing a new apply for %s on the latest main commit",
			target.Name,
			failed.ID,
			failed.Status,
			shortSHA(failed.Commit),
			link,
			target.Name,
		)
	}

	reason := fmt.Sprintf(
		"%s. Terrakube has not recorded an apply for %s at or after %s",
		target.Name,
		target.Name,
		shortSHA(sha),
	)
	if seen[target.Name] {
		return reason
	}

	seen[target.Name] = true

	var causes []string

	for _, name := range target.DependsOn {
		parent, ok := gate.allTargets[name]
		if !ok || seen[name] {
			continue
		}

		required, err := gate.latestAffectingAtOrBefore(ctx, sha, parent)
		if err != nil {
			return fmt.Sprintf("%s. Cannot verify %s history: %v", reason, name, err)
		}

		if required == "" {
			continue
		}

		outcome, job, err := service.evaluateWorkspaceAtOrAfter(ctx, gate, parent, required)
		if err != nil {
			return fmt.Sprintf("%s. Cannot verify %s: %v", reason, name, err)
		}

		if outcome == outcomeFailed || outcome == outcomeMissing {
			causes = append(causes, service.blockingReason(ctx, gate, parent, required, job, seen))
		}
	}

	if len(causes) > 0 {
		return target.Name + ", which waits for " + strings.Join(causes, ". Also blocked by ")
	}

	return reason + ". Check for active work before queuing a new apply for " + target.Name + " on the latest main commit"
}
