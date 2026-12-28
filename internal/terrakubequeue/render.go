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
	mainPlanMarker          = "<!-- terrakube-main-plan -->"
	mainPlanHeading         = "📋 Terrakube Plan (Main)"
	planCommentMarker       = "<!-- terrakube-plan -->"
	applyCommentMarker      = "<!-- terrakube-apply -->"
	planCommentHeading      = "🔍 Terrakube Plan (PR)"
	applyCommentHeading     = "🚀 Terrakube Apply (Main)"
	stepStatusNotExecuted   = "notExecuted"
	dashboardRunPathFormat  = "/organizations/%s/workspaces/%s/runs/%s"
	shortSHALength          = 7
	maxCommentBytes         = 58000
	minOutputBudgetBytes    = 64
	defaultFenceLength      = 3
	codeFenceLangText       = "text"
	codeFenceLangDiff       = "diff"
	diffLineMatchLen        = 4
	diffLineIndentIdx       = 1
	diffLineSymbolIdx       = 2
	diffLineRestIdx         = 3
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
	planDiffLinePattern = regexp.MustCompile(`^([ \t]+)([+-]|-\/\+|\+\/-)([ \t].*|$)`)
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
			"OpenTofu will perform the following actions:",
			"Terraform will perform the following actions:",
			"No changes.",
			"Changes to Outputs:",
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

func stageChanges(job trackedJob, kind runKind) string {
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
) string {
	header := fmt.Sprintf(
		"%s\n### %s (`%s`)\n\n",
		planCommentMarker,
		heading,
		shortCommitSHA(headSHA),
	)
	if blocked {
		header += planWarning(jobs)
	}

	return renderTable(header, runKindPlan, cfg.dashboardURL, cfg.organization, jobs)
}

func renderJobComment(
	marker string,
	heading string,
	kind runKind,
	sha string,
	dashboardURL string,
	orgID string,
	jobs []trackedJob,
) string {
	header := fmt.Sprintf("%s\n### %s (`%s`)\n\n", marker, heading, shortCommitSHA(sha))
	if kind == runKindPlan {
		if status := planStatus(jobs); status != "" {
			header += status + "\n\n"
		}
	}

	return renderTable(header, kind, dashboardURL, orgID, jobs)
}

func renderTable(
	header string,
	kind runKind,
	dashboardURL string,
	orgID string,
	jobs []trackedJob,
) string {
	var body strings.Builder
	body.WriteString(header)
	const endTable = "</table>\n"

	body.WriteString("<table>\n<tr><th>Workspace</th><th>Changes</th><th>Run</th></tr>\n")

	budget := (maxCommentBytes - body.Len() - len(endTable)) / max(1, len(jobs))

	for _, job := range jobs {
		label := "#" + html.EscapeString(job.jobID)
		link := "<code>" + label + "</code>"
		url := formatRunURL(dashboardURL, orgID, job.workspaceID, job.jobID)
		if url != "" {
			link = fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(url), label)
		}

		prefix := "<tr><td><details><summary><code>" + html.EscapeString(job.workspaceName) +
			"</code></summary>\n\n"
		suffix := fmt.Sprintf(
			"</details></td><td valign=\"top\">%s</td><td valign=\"top\">%s</td></tr>\n",
			stageChanges(job, kind),
			link,
		)
		if isActiveStatus(job.status) || job.skipped ||
			(kind == runKindApply && job.status == reconcile.StatusNoChanges && job.output == "") {
			body.WriteString(
				"<tr><td><code>" + html.EscapeString(
					job.workspaceName,
				) + "</code>" + strings.TrimPrefix(suffix, "</details>"),
			)

			continue
		}

		body.WriteString(prefix)
		writeJobOutput(&body, job, kind, budget-len(prefix)-len(suffix))
		body.WriteString(suffix)
	}

	body.WriteString(endTable)

	return truncateOutput(body.String(), maxCommentBytes)
}

func writeJobOutput(body *strings.Builder, job trackedJob, kind runKind, budget int) {
	output := strings.TrimSpace(job.output)
	if output == "" {
		output = emptyOutputMessage
	}

	lang := codeFenceLangText
	if kind == runKindPlan && !isFailureStatus(job.status) && job.counts.hasChanges() {
		output = formatPlanDiff(output)
		lang = codeFenceLangDiff
	}

	fence := safeCodeFence(output)
	prefix := fence + lang + "\n"
	suffix := "\n" + fence + "\n\n"
	budget -= len(prefix) + len(suffix)
	if job.status == reconcile.StatusFailed {
		output = truncateFailedOutput(output, budget)
	} else {
		output = truncateOutput(output, budget)
	}

	body.WriteString(prefix)
	body.WriteString(output)
	body.WriteString(suffix)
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

func formatPlanDiff(output string) string {
	lines := strings.Split(output, "\n")

	for index, line := range lines {
		matches := planDiffLinePattern.FindStringSubmatch(line)
		if len(matches) != diffLineMatchLen {
			continue
		}

		indent := matches[diffLineIndentIdx]
		symbol := matches[diffLineSymbolIdx]
		rest := matches[diffLineRestIdx]

		lines[index] = symbol[:1] + indent + symbol[1:] + rest
	}

	return strings.Join(lines, "\n")
}
