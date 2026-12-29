package terrakubequeue

import (
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const (
	mainPlanMarker               = "<!-- terrakube-main-plan -->"
	mainPlanHeading              = "📋 Terrakube Plan (Main)"
	planCommentMarker            = "<!-- terrakube-plan -->"
	applyCommentMarker           = "<!-- terrakube-apply -->"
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
	middleTruncationNotice  = "\n... (middle output truncated; see full log in Terrakube) ...\n"
	failedOutputHeadDivisor = 4
	newlineBoundaryDivisor  = 2
	emptyOutputMessage      = "Terrakube did not return step output."
	summaryNoChanges        = "No changes"
	summaryChanges          = "Changes"
	summaryApplied          = "Applied"
	summaryFailed           = "Failed"
	summaryCancelled        = "Cancelled"
	summaryRejected         = "Rejected"
	summaryCompleted        = "Completed"
	summaryPending          = "Pending"
	summaryQueued           = "Queued"
	summaryRunning          = "Running"
	summaryWaitingApproval  = "Waiting for approval"
	summaryApproved         = "Approved"
	emojiPending            = "⏳"
	emojiRunning            = "🔄"
	emojiWaitingApproval    = "⏸️"
	emojiApproved           = "👍"
	emojiSuccess            = "✅"
	emojiPlanChanges        = "📝"
	emojiFailed             = "❌"
	emojiCancelled          = "🚫"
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
	workspaceName string
	workspaceID   string
	jobID         string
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
	if dashboardURL == "" {
		return ""
	}

	return strings.TrimRight(dashboardURL, httpPathSeparator) + fmt.Sprintf(
		dashboardRunPathFormat,
		orgID,
		workspaceID,
		jobID,
	)
}

func renderEmptyPlanComment(headSHA string) string {
	short := shortCommitSHA(headSHA)

	return fmt.Sprintf(
		"%s\n### %s (`%s`)\n\nCommit `%s` affects zero enrolled workspaces.\n",
		planCommentMarker,
		planCommentHeading,
		short,
		short,
	)
}

func planWarning(jobs []trackedJob) string {
	total := 0

	for _, job := range jobs {
		total += job.counts.destroy
	}

	unit := "resources"
	if total == 1 {
		unit = "resource"
	}

	return fmt.Sprintf(
		"> ⛔ **This plan would destroy %d %s!**  \n> The pull request requires the `%s` label.\n\n",
		total,
		unit,
		allowDestroyLabel,
	)
}

func coupledDestroyWarning(pairs []coupledDestroyPair) string {
	labels := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		labels = append(labels, fmt.Sprintf("`%s` depends on `%s`", pair.downstream, pair.upstream))
	}

	return fmt.Sprintf(
		"> ⛔ **This plan destroys resources in both upstream and downstream workspaces!**  \n"+
			"> Static `depends_on` ordering applies upstream workspaces before downstream workspaces, "+
			"which can revoke permissions or infrastructure needed during downstream teardown. "+
			"Split teardown into separate pull requests (destroy downstream first, then upstream): %s.\n\n",
		strings.Join(labels, ", "),
	)
}

func stageChanges(job trackedJob, kind runKind) string {
	if job.supersededBy != "" {
		return "⏭️ Skipped (superseded by " + html.EscapeString(
			shortCommitSHA(job.supersededBy),
		) + ")"
	}

	if job.blockedReason != "" {
		return "⛔ Blocked: " + html.EscapeString(job.blockedReason)
	}

	if job.skipped {
		return "⏭️ Skipped"
	}

	if job.stateFailure != "" {
		return emojiFailed + " " + html.EscapeString(job.stateFailure)
	}

	counts := job.counts
	if job.status != reconcile.StatusCompleted || !counts.hasChanges() {
		emoji, label := statusDisplay(job.status, kind, counts)

		return html.EscapeString(formatStatusCell(emoji, label))
	}

	var changes []string

	if counts.imported > 0 {
		changes = append(changes, fmt.Sprintf("📥 import:%d", counts.imported))
	}

	if counts.add > 0 {
		changes = append(changes, fmt.Sprintf("🟢 +%d", counts.add))
	}

	if counts.change > 0 {
		changes = append(changes, fmt.Sprintf("🟡 ~%d", counts.change))
	}

	if counts.destroy > 0 {
		changes = append(changes, fmt.Sprintf("🔴 <strong>-%d</strong>", counts.destroy))
	}

	return strings.Join(changes, "&emsp;")
}

func renderPlanResults(
	heading string,
	headSHA string,
	cfg planConfig,
	jobs []trackedJob,
	blocked bool,
	coupledPairs []coupledDestroyPair,
) []string {
	header := commentHeading(heading, headSHA)
	first := planCommentMarker + "\n" + header
	if len(coupledPairs) > 0 {
		first += coupledDestroyWarning(coupledPairs)
	}

	if blocked {
		first += planWarning(jobs)
	}

	return renderComments(first, header, runKindPlan, cfg.dashboardURL, cfg.organization, jobs)
}

func commentHeading(heading, sha string) string {
	return fmt.Sprintf("### %s (`%s`)\n\n", heading, shortCommitSHA(sha))
}

func renderJobComment(
	marker string,
	heading string,
	kind runKind,
	sha string,
	dashboardURL string,
	orgID string,
	jobs []trackedJob,
) []string {
	header := commentHeading(heading, sha)

	return renderComments(marker+"\n"+header, header, kind, dashboardURL, orgID, jobs)
}

func workspaceRow(job trackedJob, kind runKind, dashboardURL, orgID string) string {
	link := "-"
	if job.jobID != "" {
		label := "#" + html.EscapeString(job.jobID)
		link = "<code>" + label + "</code>"
		if url := formatRunURL(dashboardURL, orgID, job.workspaceID, job.jobID); url != "" {
			link = fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(url), label)
		}
	}

	return fmt.Sprintf(
		"<tr><td><code>%s</code></td><td valign=\"top\">%s</td><td valign=\"top\">%s</td></tr>\n",
		html.EscapeString(job.workspaceName),
		stageChanges(job, kind),
		link,
	)
}

func workspaceOutput(job trackedJob, kind runKind) (string, string) {
	if isActiveStatus(job.status) || job.skipped || job.supersededBy != "" ||
		job.blockedReason != "" || job.status == reconcile.StatusNoChanges {
		return "", ""
	}

	if kind == runKindPlan && !isFailureStatus(job.status) {
		changes := planChanges(job.output)
		if changes != "" {
			return changes, codeFenceLangDiff
		}

		if job.counts.hasCounts && !job.counts.hasChanges() {
			return "", ""
		}

		return "Terrakube did not return a recognizable plan diff. Check the workspace run.", codeFenceLangText
	}

	output := strings.TrimSpace(job.output)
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

func truncateFailedOutput(content string, maxBytes int) string {
	if maxBytes < minOutputBudgetBytes {
		maxBytes = minOutputBudgetBytes
	}

	if len(content) <= maxBytes {
		return content
	}

	limit := maxBytes - len(middleTruncationNotice)
	if limit <= 0 {
		return strings.TrimSpace(middleTruncationNotice)
	}

	headLimit := limit / failedOutputHeadDivisor
	tailLimit := limit - headLimit

	headCut := headLimit
	for headCut > 0 && !utf8.RuneStart(content[headCut]) {
		headCut--
	}

	head := content[:headCut]
	if newline := strings.LastIndex(head, "\n"); newline > headCut/newlineBoundaryDivisor {
		head = head[:newline]
	}

	head = strings.TrimRight(head, "\n")

	tailStart := len(content) - tailLimit
	for tailStart < len(content) && !utf8.RuneStart(content[tailStart]) {
		tailStart++
	}

	tail := content[tailStart:]
	if newline := strings.Index(tail, "\n"); newline >= 0 &&
		newline < len(tail)/newlineBoundaryDivisor {
		tail = tail[newline+1:]
	}

	tail = strings.TrimLeft(tail, "\n")

	if head == "" {
		return strings.TrimLeft(middleTruncationNotice, "\n") + tail
	}

	if tail == "" {
		return head + strings.TrimRight(middleTruncationNotice, "\n")
	}

	return head + middleTruncationNotice + tail
}
