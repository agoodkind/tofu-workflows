package terrakubequeue

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

// Only multipart comments need space for a marker and link.
const continuationOverhead = 256

type workspaceSection struct {
	start, content, end string
}

type detailsHeader struct {
	workspaceRun

	Fence, Language string
	Lookup          string
}

func renderComments(
	first string,
	heading string,
	kind runKind,
	dashboardURL string,
	orgID string,
	jobs []trackedJob,
) ([]string, error) {
	return renderCommentsWithDetails(first, heading, kind, dashboardURL, orgID, jobs, true)
}

func renderCommentsWithDetails(
	first string,
	heading string,
	kind runKind,
	dashboardURL string,
	orgID string,
	jobs []trackedJob,
	includeDetails bool,
) ([]string, error) {
	if summary := queueSummary(jobs); summary != "" {
		first += summary + "\n\n"
	}

	showChecks := slices.ContainsFunc(jobs, func(job trackedJob) bool { return job.checkID != 0 })
	tableStart, err := renderTemplate("tableStart", showChecks)
	if err != nil {
		return nil, err
	}

	tableEnd, err := renderTemplate("tableEnd", "")
	if err != nil {
		return nil, err
	}

	rows := make([]string, 0, len(jobs))
	sections := make([]workspaceSection, 0, len(jobs))
	size := len(first) + len(tableStart) + len(tableEnd)

	for _, job := range jobs {
		row, err := workspaceRow(job, kind, dashboardURL, orgID, showChecks)
		if err != nil {
			return nil, err
		}

		rows = append(rows, row)
		size += len(row)
	}

	logBudget := maxCommentBytes - size

	for _, job := range jobs {
		if !includeDetails {
			break
		}

		content, language := workspaceOutput(job, kind)
		if content == "" {
			continue
		}

		lookup := ""
		if job.status == reconcile.StatusFailed && validJobID(job.jobID) {
			lookup = job.logLookup(dashboardURL)
		}

		header := detailsHeader{
			job.run(dashboardURL, orgID),
			safeCodeFence(content),
			language,
			lookup,
		}
		start, err := renderTemplate("detailsStart", header)
		if err != nil {
			return nil, err
		}

		end, err := renderTemplate("detailsEnd", header.Fence)
		if err != nil {
			return nil, err
		}

		section := workspaceSection{start: start, content: content, end: end}

		// Split failures across comments so every diagnostic line remains available.
		if language == codeFenceLangText && job.status != reconcile.StatusFailed {
			budget := logBudget - len(section.start) - len(section.end)
			section.content = truncateOutput(content, budget)
		}

		size += len(section.start) + len(section.content) + len(section.end)
		sections = append(sections, section)
	}

	writer := commentWriter{heading: heading, limit: maxCommentBytes}
	if size > maxCommentBytes {
		writer.limit -= continuationOverhead
	}

	writer.body.WriteString(first)
	if err := writer.table(rows, tableStart, tableEnd); err != nil {
		return nil, err
	}

	for _, section := range sections {
		if err := writer.details(section); err != nil {
			return nil, err
		}
	}

	return append(writer.pages, writer.body.String()), nil
}

type commentWriter struct {
	heading string
	limit   int
	pages   []string
	body    strings.Builder
}

func (writer *commentWriter) nextPartHeading() (string, error) {
	currentPart := len(writer.pages) + 1

	return renderTemplate("partHeading", currentPart+1)
}

func (writer *commentWriter) nextPage(partHeading string) {
	writer.pages = append(writer.pages, writer.body.String())
	writer.body.Reset()
	writer.body.WriteString(writer.heading)
	writer.body.WriteString(partHeading)
}

func (writer *commentWriter) table(rows []string, tableStart, tableEnd string) error {
	writer.body.WriteString(tableStart)

	for _, row := range rows {
		if writer.body.Len()+len(row)+len(tableEnd) > writer.limit {
			heading, err := writer.nextPartHeading()
			if err != nil {
				return err
			}

			writer.body.WriteString(tableEnd)
			writer.nextPage(heading)
			writer.body.WriteString(tableStart)
		}

		writer.body.WriteString(row)
	}

	writer.body.WriteString(tableEnd)

	return nil
}

func (writer *commentWriter) details(section workspaceSection) error {
	capacity := writer.limit - len(section.start) - len(section.end)
	remaining := section.content

	for remaining != "" {
		heading, err := writer.nextPartHeading()
		if err != nil {
			return err
		}

		available := capacity - writer.body.Len()
		fresh := capacity - len(writer.heading) - len(heading)
		if fresh < utf8.UTFMax {
			return errMissingComment
		}

		cut := sectionBoundary(remaining, available, fresh)
		if cut > 0 {
			writer.body.WriteString(section.start)
			writer.body.WriteString(remaining[:cut])
			writer.body.WriteString(section.end)
			remaining = remaining[cut:]
		}

		if remaining != "" {
			writer.nextPage(heading)
		}
	}

	return nil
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
