package terrakubequeue

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
	"github.com/sethvargo/go-githubactions"
)

const (
	stateFailureMessage = "The state write failed"
	stateRecoveryAdvice = ". Verify remote state against live resources before retrying."
)

var (
	stateFailureHeading = regexp.MustCompile(
		`(?m)^[ \t│]*Error: Failed to (?:save state|persist state to backend)[ \t]*$`,
	)
	stateHTTPError = regexp.MustCompile(
		`(?m)^[ \t│]*Error saving state: HTTP error: ([45][0-9]{2})[ \t]*$`,
	)
)

// Copy only the status code. Backend errors can contain credentials.
func stateFailureNotice(status reconcile.Status, output string) string {
	if status != reconcile.StatusFailed || !stateFailureHeading.MatchString(output) {
		return ""
	}

	message := stateFailureMessage
	if match := stateHTTPError.FindStringSubmatch(output); match != nil {
		code, _ := strconv.Atoi(match[1])
		message += " (" + strings.TrimSpace("HTTP "+match[1]+" "+http.StatusText(code)) + ")"
	}

	return message + stateRecoveryAdvice
}

func (job trackedJob) failureSummary() string {
	line := fmt.Sprintf("%s (job %s: %s)", job.workspaceName, job.jobID, job.status)
	if job.stateFailure != "" {
		line += " " + job.stateFailure
	}

	return line
}

func (service Service) annotateStateFailures(cfg submitConfig, jobs []trackedJob) {
	if service.deps.Output == nil || service.deps.Environment("GITHUB_ACTIONS") != "true" {
		return
	}

	streamer := newJobStreamer(service.deps.Output)

	for _, job := range jobs {
		if job.stateFailure == "" {
			continue
		}

		message := job.failureSummary()
		link := formatRunURL(cfg.dashboardURL, cfg.organization, job.workspaceID, job.jobID)
		if link != "" {
			message += " " + link
		}

		command := githubactions.Command{Name: "error", Message: message}
		streamer.write(command.String() + streamNewline)
	}
}
