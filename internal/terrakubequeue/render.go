package terrakubequeue

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const (
	mainPlanHeading              = "📋 Terrakube Plan (Main)"
	planCommentHeading           = "🔍 Terrakube Plan (PR)"
	applyCommentHeading          = "🚀 Terrakube Apply (Main)"
	stepStatusNotExecuted        = "notExecuted"
	dashboardWorkspacePathFormat = "/organizations/%s/workspaces/%s"
	dashboardRunPathFormat       = "/organizations/%s/workspaces/%s/runs/%s"
	shortSHALength               = 7
	maxCommentBytes              = 58000
	minOutputBudgetBytes         = 64
	defaultFenceLength           = 3
	codeFenceLangText            = "text"
	codeFenceLangDiff            = "diff"

	resourceCountMatchLen   = 5
	resourceCountImportIdx  = 1
	resourceCountAddIdx     = 2
	resourceCountChangeIdx  = 3
	resourceCountDestroyIdx = 4
	truncationNotice        = "\n... (output truncated; see full log in Terrakube)"

	newlineBoundaryDivisor = 2
	emptyOutputMessage     = "Terrakube did not return step output."
	summaryNoChanges       = "No changes"
	summaryChanges         = "Changes"
	summaryApplied         = "Applied"
	summaryFailed          = "Failed"
	summaryCancelled       = "Cancelled"
	summaryRejected        = "Rejected"
	summaryCompleted       = "Completed"
	summaryPending         = "Pending"
	summaryQueued          = "Queued"
	summaryRunning         = "Running"
	summaryWaitingApproval = "Waiting for approval"
	summaryApproved        = "Approved"
	emojiPending           = "⏳"
	emojiRunning           = "🔄"
	emojiWaitingApproval   = "⏸️"
	emojiApproved          = "👍"
	emojiSuccess           = "✅"
	emojiPlanChanges       = "📝"
	emojiFailed            = "❌"
	emojiCancelled         = "🚫"
)

type runKind string

const (
	runKindPlan  runKind = "plan"
	runKindApply runKind = "apply"
)

var (
	ansiCSIPattern     = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCPattern     = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiTwoBytePattern = regexp.MustCompile(`\x1b[@-Z\\-_]`)
	planSummaryPattern = regexp.MustCompile(
		`Plan: (?:([0-9]+) to import, )?([0-9]+) to add, ([0-9]+) to change, ([0-9]+) to destroy\.`,
	)
	applySummaryPattern = regexp.MustCompile(
		`Apply complete! Resources: (?:([0-9]+) imported, )?([0-9]+) added, ([0-9]+) changed, ([0-9]+) destroyed\.`,
	)
)

type resourceCounts struct {
	hasCounts bool
	imported  int
	add       int
	change    int
	destroy   int
}

func (counts resourceCounts) hasChanges() bool {
	return counts.hasCounts &&
		(counts.imported > 0 || counts.add > 0 || counts.change > 0 || counts.destroy > 0)
}

type trackedJob struct {
	diagnostics   runDiagnostics
	workspaceName string
	workspaceID   string
	jobID         string
	checkID       int64
	checkURL      string
	status        reconcile.Status
	counts        resourceCounts
	output        string
	stateFailure  string
	supersededBy  string
	blockedReason string
	skipped       bool
}

func isActiveStatus(status reconcile.Status) bool {
	switch status {
	case reconcile.StatusPending,
		reconcile.StatusQueue,
		reconcile.StatusRunning,
		reconcile.StatusWaitingApproval,
		reconcile.StatusApproved:
		return true
	case reconcile.StatusCompleted,
		reconcile.StatusNoChanges,
		reconcile.StatusFailed,
		reconcile.StatusCancelled,
		reconcile.StatusRejected:
		return false
	default:
		return false
	}
}

func isTerminalStatus(status reconcile.Status) bool {
	switch status {
	case reconcile.StatusCompleted,
		reconcile.StatusNoChanges,
		reconcile.StatusFailed,
		reconcile.StatusCancelled,
		reconcile.StatusRejected:
		return true
	case reconcile.StatusPending,
		reconcile.StatusQueue,
		reconcile.StatusRunning,
		reconcile.StatusWaitingApproval,
		reconcile.StatusApproved:
		return false
	default:
		return false
	}
}

func isPlanSettledStatus(status reconcile.Status) bool {
	return isTerminalStatus(status) || status == reconcile.StatusWaitingApproval
}

func isFailureStatus(status reconcile.Status) bool {
	switch status {
	case reconcile.StatusFailed, reconcile.StatusCancelled, reconcile.StatusRejected:
		return true
	case reconcile.StatusPending,
		reconcile.StatusQueue,
		reconcile.StatusRunning,
		reconcile.StatusWaitingApproval,
		reconcile.StatusApproved,
		reconcile.StatusCompleted,
		reconcile.StatusNoChanges:
		return false
	default:
		return false
	}
}

func statusDisplay(
	status reconcile.Status,
	kind runKind,
	counts resourceCounts,
) (string, string) {
	switch status {
	case reconcile.StatusPending:
		return emojiPending, summaryPending
	case reconcile.StatusQueue:
		return emojiPending, summaryQueued
	case reconcile.StatusRunning:
		return emojiRunning, summaryRunning
	case reconcile.StatusWaitingApproval:
		return emojiWaitingApproval, summaryWaitingApproval
	case reconcile.StatusApproved:
		return emojiApproved, summaryApproved
	case reconcile.StatusNoChanges:
		return emojiSuccess, summaryNoChanges
	case reconcile.StatusFailed:
		return emojiFailed, summaryFailed
	case reconcile.StatusCancelled:
		return emojiCancelled, summaryCancelled
	case reconcile.StatusRejected:
		return emojiCancelled, summaryRejected
	case reconcile.StatusCompleted:
		if !counts.hasCounts {
			return emojiSuccess, summaryCompleted
		}

		if !counts.hasChanges() {
			return emojiSuccess, summaryNoChanges
		}

		if kind == runKindApply {
			return emojiSuccess, summaryApplied
		}

		return emojiPlanChanges, summaryChanges
	default:
		return "", string(status)
	}
}

func shortCommitSHA(sha string) string {
	if len(sha) > shortSHALength {
		return sha[:shortSHALength]
	}

	return sha
}

func stripANSI(raw string) string {
	cleaned := ansiOSCPattern.ReplaceAllString(raw, "")
	cleaned = ansiCSIPattern.ReplaceAllString(cleaned, "")
	cleaned = ansiTwoBytePattern.ReplaceAllString(cleaned, "")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")

	return cleaned
}

func extractPlanCounts(status reconcile.Status, cleanedOutput string) resourceCounts {
	return extractCountsForStatus(status, planSummaryPattern, cleanedOutput)
}

func extractApplyCounts(status reconcile.Status, cleanedOutput string) resourceCounts {
	return extractCountsForStatus(status, applySummaryPattern, cleanedOutput)
}

func extractCountsForStatus(
	status reconcile.Status,
	pattern *regexp.Regexp,
	cleanedOutput string,
) resourceCounts {
	switch status {
	case reconcile.StatusNoChanges:
		return resourceCounts{hasCounts: true}
	case reconcile.StatusCompleted:
		return parseResourceCounts(pattern, cleanedOutput)
	case reconcile.StatusPending,
		reconcile.StatusQueue,
		reconcile.StatusRunning,
		reconcile.StatusWaitingApproval,
		reconcile.StatusApproved,
		reconcile.StatusFailed,
		reconcile.StatusCancelled,
		reconcile.StatusRejected:
		return resourceCounts{}
	default:
		return resourceCounts{}
	}
}

func parseResourceCounts(pattern *regexp.Regexp, cleanedOutput string) resourceCounts {
	matches := pattern.FindStringSubmatch(cleanedOutput)
	if len(matches) == resourceCountMatchLen {
		var imported int

		if matches[resourceCountImportIdx] != "" {
			parsedImport, err := strconv.Atoi(matches[resourceCountImportIdx])
			if err != nil {
				return resourceCounts{}
			}

			imported = parsedImport
		}

		addCount, addErr := strconv.Atoi(matches[resourceCountAddIdx])
		changeCount, changeErr := strconv.Atoi(matches[resourceCountChangeIdx])
		destroyCount, destroyErr := strconv.Atoi(matches[resourceCountDestroyIdx])
		if addErr != nil || changeErr != nil || destroyErr != nil {
			return resourceCounts{}
		}

		return resourceCounts{
			hasCounts: true,
			imported:  imported,
			add:       addCount,
			change:    changeCount,
			destroy:   destroyCount,
		}
	}

	if strings.Contains(cleanedOutput, "No changes.") {
		return resourceCounts{hasCounts: true}
	}

	return resourceCounts{}
}

func trimPlanOutput(cleaned string) string {
	return trimOutputFromMarkers(
		cleaned,
		[]string{
			"Note: Objects have changed outside of",
			"OpenTofu used the selected providers",
			"Terraform used the selected providers",
			openTofuActions,
			terraformActions,
			"No changes.",
			planOutputs,
			"Plan:",
			"╷",
			"Error:",
		},
	)
}

func trimApplyOutput(cleaned string) string {
	return trimOutputFromMarkers(
		cleaned,
		[]string{
			"Creating...",
			"Modifying...",
			"Destroying...",
			"Creation complete",
			"Modifications complete",
			"Destruction complete",
			"Apply complete!",
			"No changes.",
			"Outputs:",
			"╷",
			"Error:",
		},
	)
}

func trimOutputFromMarkers(cleaned string, markers []string) string {
	trimmed := strings.TrimSpace(cleaned)
	if trimmed == "" {
		return ""
	}

	lines := strings.Split(trimmed, "\n")

	for index, line := range lines {
		candidate := strings.TrimSpace(line)

		for _, marker := range markers {
			if strings.HasPrefix(candidate, marker) || strings.Contains(candidate, marker) {
				return strings.TrimSpace(strings.Join(lines[index:], "\n"))
			}
		}
	}

	return trimmed
}

func selectStepByName(steps []jobStep, target string) (jobStep, bool) {
	for _, step := range steps {
		if strings.EqualFold(strings.TrimSpace(step.Name), target) {
			return step, true
		}
	}

	for _, step := range steps {
		if strings.Contains(strings.ToLower(step.Name), target) {
			return step, true
		}
	}

	return jobStep{}, false
}

func formatWorkspaceURL(dashboardURL, orgID, workspaceID string) string {
	if dashboardURL == "" || orgID == "" || workspaceID == "" {
		return ""
	}

	return strings.TrimRight(dashboardURL, httpPathSeparator) + fmt.Sprintf(
		dashboardWorkspacePathFormat,
		orgID,
		workspaceID,
	)
}

func formatRunURL(dashboardURL, orgID, workspaceID, jobID string) string {
	if dashboardURL == "" || orgID == "" || workspaceID == "" || jobID == "" {
		return ""
	}

	return strings.TrimRight(dashboardURL, httpPathSeparator) + fmt.Sprintf(
		dashboardRunPathFormat,
		orgID,
		workspaceID,
		jobID,
	)
}

func renderEmptyPlanComment(headSHA string) (string, error) {
	body, err := renderTemplate(
		"emptyPlan",
		headingData{planCommentHeading, shortCommitSHA(headSHA)},
	)
	if err != nil {
		return "", err
	}

	return planCommentMarker + "\n" + body, nil
}

func planWarning(jobs []trackedJob) (string, error) {
	total := 0

	for _, job := range jobs {
		total += job.counts.destroy
	}

	return renderTemplate("destroyWarning", destroyWarning{total, allowDestroyLabel})
}

func coupledDestroyWarning(pairs []coupledDestroyPair) (string, error) {
	dependencies := make([]dependencyWarning, 0, len(pairs))
	for _, pair := range pairs {
		dependencies = append(dependencies, dependencyWarning{pair.downstream, pair.upstream})
	}

	return renderTemplate("coupledWarning", dependencies)
}

func hasMaintenanceNotice(output string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Maintenance required:") {
			return true
		}
	}

	return false
}

func maintenanceWorkspaces(jobs []trackedJob) []string {
	var names []string

	for _, job := range jobs {
		if hasMaintenanceNotice(job.output) {
			names = append(names, job.workspaceName)
		}
	}

	return names
}

func maintenanceBanner(jobs []trackedJob, manualLabel string) (string, error) {
	workspaces := maintenanceWorkspaces(jobs)
	if len(workspaces) == 0 && manualLabel == "" {
		return "", nil
	}

	return renderTemplate(
		"maintenanceWarning",
		maintenanceWarning{Workspaces: workspaces, Label: manualLabel},
	)
}

func renderPlanResults(
	heading string,
	headSHA string,
	cfg planConfig,
	jobs []trackedJob,
	blocked bool,
	coupledPairs []coupledDestroyPair,
) ([]string, error) {
	header, err := renderTemplate("heading", headingData{heading, shortCommitSHA(headSHA)})
	if err != nil {
		return nil, err
	}

	first := planCommentMarker + "\n" + header + stackNotice(cfg.baseBranch)
	maintenanceNotice, err := maintenanceBanner(jobs, cfg.manualMaintenanceLabel)
	if err != nil {
		return nil, err
	}

	if cfg.reviewed && cfg.manualMaintenanceLabel == "" {
		maintenanceNotice = "> ⚠️ The repository owner marked this revision as a maintenance false positive. " +
			"Terrakube still reports warnings. A new commit requires fresh approval.\n\n"
	}

	first += maintenanceNotice

	if len(coupledPairs) > 0 {
		warning, err := coupledDestroyWarning(coupledPairs)
		if err != nil {
			return nil, err
		}

		first += warning
	}

	if blocked {
		warning, err := planWarning(jobs)
		if err != nil {
			return nil, err
		}

		first += warning
	}

	return renderCommentsWithDetails(
		first,
		header,
		runKindPlan,
		cfg.dashboardURL,
		cfg.organization,
		jobs,
		!cfg.compactComments,
	)
}

func renderJobComment(
	marker string,
	heading string,
	kind runKind,
	sha string,
	dashboardURL string,
	orgID string,
	jobs []trackedJob,
) ([]string, error) {
	header, err := renderTemplate("heading", headingData{heading, shortCommitSHA(sha)})
	if err != nil {
		return nil, err
	}

	return renderComments(marker+"\n"+header, header, kind, dashboardURL, orgID, jobs)
}

type workspaceRun struct {
	Name, JobID, URL, CheckURL string
	CheckID                    int64
}

func (job trackedJob) run(dashboardURL, orgID string) workspaceRun {
	return workspaceRun{
		Name:     job.workspaceName,
		JobID:    job.jobID,
		URL:      formatRunURL(dashboardURL, orgID, job.workspaceID, job.jobID),
		CheckURL: job.checkURL,
		CheckID:  job.checkID,
	}
}

type rowData struct {
	workspaceRun

	ShowChecks                     bool
	Status                         string
	Imported, Add, Change, Destroy int
}

func workspaceRow(
	job trackedJob,
	kind runKind,
	dashboardURL string,
	orgID string,
	showChecks bool,
) (string, error) {
	var row rowData
	row.ShowChecks = showChecks
	row.workspaceRun = job.run(dashboardURL, orgID)
	switch {
	case job.supersededBy != "":
		row.Status = "⏭️ Skipped (superseded by " + shortCommitSHA(job.supersededBy) + ")"
	case job.blockedReason != "":
		row.Status = "⛔ Blocked: " + job.blockedReason
	case job.skipped:
		row.Status = "⏭️ Skipped"
	case job.stateFailure != "":
		row.Status = emojiFailed + " " + job.stateFailure
	case job.status == reconcile.StatusCompleted && job.counts.hasChanges():
		row.Imported = job.counts.imported
		row.Add = job.counts.add
		row.Change = job.counts.change
		row.Destroy = job.counts.destroy
	default:
		row.Status = formatStatusCell(statusDisplay(job.status, kind, job.counts))
	}

	return renderTemplate("row", row)
}

func workspaceOutput(job trackedJob, kind runKind) (string, string) {
	if isActiveStatus(job.status) || job.skipped || job.supersededBy != "" ||
		job.blockedReason != "" || job.status == reconcile.StatusNoChanges {
		return "", ""
	}

	if kind == runKindPlan && !isFailureStatus(job.status) {
		changes := planChanges(job.output)
		var notices strings.Builder

		for line := range strings.SplitSeq(job.output, "\n") {
			if strings.HasPrefix(line, "Maintenance required:") ||
				strings.HasPrefix(line, "Run tofu-workflows maintenance begin") {
				notices.WriteString("\n" + line)
			}
		}

		changes += notices.String()
		if changes != "" {
			return changes, codeFenceLangDiff
		}

		if job.counts.hasCounts && !job.counts.hasChanges() {
			return "", ""
		}

		return "Terrakube did not return a recognizable plan diff. Check the workspace run.", codeFenceLangText
	}

	output := strings.TrimSpace(job.output)
	if job.status == reconcile.StatusFailed && validJobID(job.jobID) {
		return job.failureReport(output), codeFenceLangText
	}

	if output == "" {
		output = emptyOutputMessage
	}

	return output, codeFenceLangText
}

func formatStatusCell(emoji, label string) string {
	if emoji == "" {
		return label
	}

	return emoji + " " + label
}

func safeCodeFence(content string) string {
	fence := strings.Repeat("`", defaultFenceLength)
	for strings.Contains(content, fence) {
		fence += "`"
	}

	return fence
}

func truncateOutput(content string, maxBytes int) string {
	if maxBytes < minOutputBudgetBytes {
		maxBytes = minOutputBudgetBytes
	}

	if len(content) <= maxBytes {
		return content
	}

	limit := maxBytes - len(truncationNotice)
	if limit <= 0 {
		return strings.TrimSpace(truncationNotice)
	}

	cut := limit
	for cut > 0 && !utf8.RuneStart(content[cut]) {
		cut--
	}

	prefix := content[:cut]
	if newline := strings.LastIndex(prefix, "\n"); newline > cut/newlineBoundaryDivisor {
		prefix = prefix[:newline]
	}

	return strings.TrimRight(prefix, "\n") + truncationNotice
}
