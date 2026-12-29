package terrakubequeue

import (
	"fmt"
	"html"
	"strings"
	"unicode/utf8"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const (
	tableStart = "<table>\n<tr><th>Workspace</th><th>Changes</th><th>Run</th></tr>\n"
	tableEnd   = "</table>\n"
	// Only multipart comments need space for a marker and link.
	continuationOverhead = 256
)

type workspaceSection struct {
	start, content, end string
}

func renderComments(
	first string,
	heading string,
	kind runKind,
	dashboardURL string,
	orgID string,
	jobs []trackedJob,
) []string {
	rows := make([]string, 0, len(jobs))
	sections := make([]workspaceSection, 0, len(jobs))
	size := len(first) + len(tableStart) + len(tableEnd)

	for _, job := range jobs {
		row := workspaceRow(job, kind, dashboardURL, orgID)
		rows = append(rows, row)
		size += len(row)
	}

	logBudget := maxCommentBytes - size

	for _, job := range jobs {
		content, language := workspaceOutput(job, kind)
		if content == "" {
			continue
		}

		fence := safeCodeFence(content)
		section := workspaceSection{
			start: "\n<details><summary><code>" + html.EscapeString(job.workspaceName) +
				"</code></summary>\n\n" + fence + language + "\n",
			content: content,
			end:     "\n" + fence + "\n\n</details>\n",
		}

		// Keep the final error when a job log exceeds a full comment.
		if language == codeFenceLangText {
			budget := logBudget - len(section.start) - len(section.end)
			if job.status == reconcile.StatusFailed {
				section.content = truncateFailedOutput(content, budget)
			} else {
				section.content = truncateOutput(content, budget)
			}
		}

		size += len(section.start) + len(section.content) + len(section.end)
		sections = append(sections, section)
	}

	writer := commentWriter{heading: heading, limit: maxCommentBytes}
	if size > maxCommentBytes {
		writer.limit -= continuationOverhead
	}

	writer.body.WriteString(first)
	writer.table(rows)

	for _, section := range sections {
		if !writer.details(section) {
			return nil
		}
	}

	return append(writer.pages, writer.body.String())
}

type commentWriter struct {
	heading string
	limit   int
	pages   []string
	body    strings.Builder
}

func (writer *commentWriter) nextPage() {
	writer.pages = append(writer.pages, writer.body.String())
	writer.body.Reset()
	writer.body.WriteString(writer.heading)
	writer.body.WriteString(partHeading(len(writer.pages)))
}

func partHeading(previousPages int) string {
	return fmt.Sprintf("**Part %d**\n", previousPages+1)
}

func (writer *commentWriter) table(rows []string) {
	writer.body.WriteString(tableStart)

	for _, row := range rows {
		if writer.body.Len()+len(row)+len(tableEnd) > writer.limit {
			writer.body.WriteString(tableEnd)
			writer.nextPage()
			writer.body.WriteString(tableStart)
		}

		writer.body.WriteString(row)
	}

	writer.body.WriteString(tableEnd)
}

func (writer *commentWriter) details(section workspaceSection) bool {
	capacity := writer.limit - len(section.start) - len(section.end)
	remaining := section.content

	for remaining != "" {
		available := capacity - writer.body.Len()
		fresh := capacity - len(writer.heading) - len(partHeading(len(writer.pages)+1))
		if fresh < utf8.UTFMax {
			return false
		}

		cut := sectionBoundary(remaining, available, fresh)
		if cut > 0 {
			writer.body.WriteString(section.start)
			writer.body.WriteString(remaining[:cut])
			writer.body.WriteString(section.end)
			remaining = remaining[cut:]
		}

		if remaining != "" {
			writer.nextPage()
		}
	}

	return true
}

func resourceBoundary(content string, available int) int {
	if index := strings.LastIndex(content[:available], "\n  # "); index >= 0 {
		return index + 1
	}

	return 0
}

// Keep lines intact unless one line exceeds a full comment.
func sectionBoundary(content string, available, fresh int) int {
	if len(content) <= available {
		return len(content)
	}

	if available < utf8.UTFMax {
		return 0
	}

	if cut := resourceBoundary(content, available); cut > 0 {
		return cut
	}

	// Start the next resource on a fresh page if it fits there.
	if available < fresh && (len(content) <= fresh || resourceBoundary(content, fresh) > 0) {
		return 0
	}

	if index := strings.LastIndexByte(content[:available], '\n'); index >= 0 {
		return index + 1
	}

	for !utf8.RuneStart(content[available]) {
		available--
	}

	return available
}
