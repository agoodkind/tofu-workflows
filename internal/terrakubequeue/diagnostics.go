package terrakubequeue

import (
	_ "embed"
	"fmt"
	"html"
	"net/url"
	"strings"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

//go:embed executor.sql
var executorQuery string

type runDiagnostics struct {
	last          reconcile.Status
	history       string
	dispatchError string
	updated       string
	steps         string
}

func (details *runDiagnostics) observe(status reconcile.Status, observed time.Time) {
	if details.last == status {
		return
	}

	details.last = status
	details.history += observed.UTC().Format(time.RFC3339) + " " + string(status) + "\n"
}

func (details *runDiagnostics) record(job jobSnapshot, observed time.Time) {
	details.observe(job.Status, observed)

	if job.DispatchLastError != "" {
		details.dispatchError = job.DispatchLastError
	}

	if date := string(job.UpdatedDate); date != "" && date != "null" {
		details.updated = strings.Trim(date, "\"")
	}
}

func stepStatuses(steps []jobStep) string {
	var lines strings.Builder

	for _, step := range steps {
		fmt.Fprintf(&lines, "%s (%s) %s\n", step.Name, step.ID, step.Status)
	}

	return lines.String()
}

func (job trackedJob) failureReport(output string) string {
	var report strings.Builder

	details := job.diagnostics

	fmt.Fprintf(&report, "Terrakube run #%s failed in %s.\n", job.jobID, job.workspaceName)

	if details.dispatchError != "" {
		fmt.Fprintf(&report, "Last dispatch error: %s\n", details.dispatchError)
	}

	if details.updated != "" {
		fmt.Fprintf(&report, "Terrakube last updated the job at %s.\n", details.updated)
	}

	if details.history != "" {
		report.WriteString("The workflow observed these run states in UTC.\n" + details.history)
	}

	if details.steps != "" {
		report.WriteString("Terrakube reported these step states.\n" + details.steps)
	}

	if output == "" {
		report.WriteString(
			emptyOutputMessage + " Check the executor logs for startup and memory errors before retrying.",
		)
	} else {
		report.WriteString("\n" + output)
	}

	return report.String()
}

func (job trackedJob) logLookup(dashboard string) string {
	if strings.TrimRight(dashboard, "/") != "https://dashboard.tf.infra.goodkind.io" {
		return ""
	}

	predicate := "ResourceAttributes['k8s.namespace.name'] = 'terrakube' AND " +
		"startsWith(ResourceAttributes['k8s.pod.name'], 'job-" + job.jobID + "-')"
	query := url.Values{"whereLanguage": {"sql"}, "where": {predicate}}
	link := "https://logs.infra.goodkind.io/search?" + query.Encode()
	sql := strings.ReplaceAll(executorQuery, "{{job}}", job.jobID)

	return "[Open executor logs](" + link + ") and select the run time in UTC. " +
		"Run this query with a ClickHouse client connected to the monitoring database.\n\n" +
		"```sh\nclickhouse-client <<'SQL'\n" +
		strings.TrimSpace(sql) + "\nSQL\n```\n\n"
}

func stackNotice(base string) string {
	if base == "" || base == mainBranchName {
		return ""
	}

	return "This PR targets <code>" + html.EscapeString(base) +
		"</code>. Terrakube plans the combined branch contents against live infrastructure. " +
		"It does not simulate unapplied parent changes.\n\n"
}

func queueSummary(jobs []trackedJob) string {
	var pending, queued, running int

	for _, job := range jobs {
		switch job.status {
		case reconcile.StatusPending:
			pending++
		case reconcile.StatusQueue:
			queued++
		case reconcile.StatusRunning:
			running++
		case reconcile.StatusWaitingApproval, reconcile.StatusApproved, reconcile.StatusCompleted,
			reconcile.StatusNoChanges, reconcile.StatusFailed, reconcile.StatusCancelled, reconcile.StatusRejected:
			continue
		}
	}

	if pending+queued == 0 {
		return ""
	}

	return fmt.Sprintf(
		"Terrakube has %d waiting to start (%d pending dispatch, %d queued for startup) and %d running.",
		pending+queued,
		pending,
		queued,
		running,
	)
}
