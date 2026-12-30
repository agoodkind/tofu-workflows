package terrakubequeue

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

const (
	stepKeySeparator     = ":"
	stepStatusCompleted  = "completed"
	stepStatusFailed     = "failed"
	stepStatusPending    = "pending"
	streamNewlineByte    = '\n'
	streamNewline        = "\n"
	streamStatusFormat   = "[%s] Run #%s status: %s"
	streamStatusURLTrail = " (%s)"
	streamWaitFormat     = "Waiting %dm for Terrakube to start %d %s.\n"
	streamStepHeaderFmt  = "==> [%s] Run #%s - %s\n"
	retryApplyGuidance   = "Start a new apply directly in Terrakube on the latest main commit " +
		"(do not re-run this GitHub Actions workflow):"
	terminalLogMaxAttempts = 3
	terminalLogRetryDelay  = 2 * time.Second
)

type retryWorkspace struct {
	name string
	id   string
}

func formatRetryGuidance(
	dashboardURL string,
	orgID string,
	workspaces []retryWorkspace,
) string {
	if len(workspaces) == 0 {
		return ""
	}

	var builder strings.Builder
	builder.WriteString(retryApplyGuidance)

	for _, ws := range workspaces {
		builder.WriteString("\n- ")
		builder.WriteString(ws.name)

		if wsURL := formatWorkspaceURL(dashboardURL, orgID, ws.id); wsURL != "" {
			builder.WriteString(": ")
			builder.WriteString(wsURL)
		}
	}

	return builder.String()
}

type jobStreamer struct {
	writer      io.Writer
	offsets     map[string]int
	lastHeader  string
	lastMinute  int
	steps       map[string][]jobStep
	finished    map[string]string
	sleep       func(context.Context, time.Duration) bool
	maxAttempts int
	retryDelay  time.Duration
}

func newJobStreamer(writer io.Writer) *jobStreamer {
	return &jobStreamer{
		writer:      writer,
		steps:       make(map[string][]jobStep),
		finished:    make(map[string]string),
		offsets:     map[string]int{},
		sleep:       sleepContext,
		maxAttempts: terminalLogMaxAttempts,
		retryDelay:  terminalLogRetryDelay,
	}
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return true
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (streamer *jobStreamer) write(text string) {
	_, _ = io.WriteString(streamer.writer, text)
}

func (streamer *jobStreamer) announceRetryWorkspaces(
	orgID string,
	dashboardURL string,
	workspaces []retryWorkspace,
) {
	if streamer.writer == nil {
		return
	}

	guidance := formatRetryGuidance(dashboardURL, orgID, workspaces)
	if guidance == "" {
		return
	}

	streamer.write(guidance + streamNewline)
}

func (streamer *jobStreamer) announceJobs(orgID, dashboardURL string, jobs []trackedJob) {
	if streamer.writer == nil {
		return
	}

	for _, job := range jobs {
		if job.jobID == "" {
			continue
		}

		line := fmt.Sprintf(streamStatusFormat, job.workspaceName, job.jobID, job.status)
		runURL := formatRunURL(dashboardURL, orgID, job.workspaceID, job.jobID)
		if runURL != "" {
			line += fmt.Sprintf(streamStatusURLTrail, runURL)
		}

		streamer.write(line + streamNewline)
	}
}

func (streamer *jobStreamer) reportWaiting(jobs []trackedJob, elapsed time.Duration) {
	minutes := int(elapsed / time.Minute)
	if streamer.writer == nil || minutes <= streamer.lastMinute {
		return
	}

	streamer.lastMinute = minutes
	waiting := 0

	for _, job := range jobs {
		if job.status == reconcile.StatusPending || job.status == reconcile.StatusQueue {
			waiting++
		}
	}

	if waiting == 0 {
		return
	}

	label := "workspaces"
	if waiting == 1 {
		label = "workspace"
	}

	streamer.write(fmt.Sprintf(streamWaitFormat, minutes, waiting, label))
}

func (streamer *jobStreamer) flushInitialJobs(
	ctx context.Context,
	baseClient apiClient,
	jobs []trackedJob,
) {
	for _, job := range jobs {
		if job.jobID == "" ||
			(job.status != reconcile.StatusRunning && !isTerminalStatus(job.status)) {
			continue
		}

		client := baseClient
		client.Workspace = job.workspaceID
		streamer.flushJobSteps(ctx, client, job, isTerminalStatus(job.status))
	}
}

func (streamer *jobStreamer) onJobPolled(
	ctx context.Context,
	client apiClient,
	job trackedJob,
	prevStatus reconcile.Status,
) {
	if streamer.writer != nil && job.status != prevStatus {
		streamer.write(
			fmt.Sprintf(
				streamStatusFormat,
				job.workspaceName,
				job.jobID,
				job.status,
			) + streamNewline,
		)
	}

	streamer.flushJobSteps(ctx, client, job, isTerminalStatus(job.status))
}

func (streamer *jobStreamer) flushJobSteps(
	ctx context.Context,
	client apiClient,
	job trackedJob,
	jobTerminal bool,
) {
	delete(streamer.steps, job.jobID)
	steps, err := client.listJobSteps(ctx, job.jobID)
	if err != nil {
		slog.WarnContext(
			ctx,
			"stream list Terrakube job steps failed",
			"workspace",
			job.workspaceName,
			"job",
			job.jobID,
			"err",
			err,
		)

		return
	}

	streamer.steps[job.jobID] = steps
	if streamer.writer == nil {
		return
	}

	for _, step := range steps {
		if strings.EqualFold(step.Status, stepStatusNotExecuted) ||
			strings.EqualFold(step.Status, stepStatusPending) {
			continue
		}

		streamer.flushStepOutput(ctx, client, job, step, jobTerminal)
	}
}

func (streamer *jobStreamer) flushStepOutput(
	ctx context.Context,
	client apiClient,
	job trackedJob,
	step jobStep,
	jobTerminal bool,
) {
	key := job.jobID + stepKeySeparator + step.ID
	if _, ok := streamer.finished[key]; ok {
		return
	}

	stepDone := isStepDone(step, jobTerminal)
	attempts := 1
	if stepDone &&
		(job.status == reconcile.StatusFailed || strings.EqualFold(step.Status, stepStatusFailed)) {
		attempts = max(1, streamer.maxAttempts)
	}

	var (
		raw     string
		readErr error
	)
	offset := streamer.offsets[key]

	for attempt := 1; attempt <= attempts; attempt++ {
		raw, readErr = client.readStepOutput(ctx, job.jobID, step.ID)
		if readErr == nil && stepFlushEnd(raw, stepDone) > offset {
			break
		}

		if attempt == attempts {
			break
		}

		if streamer.sleep != nil {
			if !streamer.sleep(ctx, streamer.retryDelay) {
				break
			}
		}
	}

	if readErr != nil {
		slog.WarnContext(
			ctx,
			"stream read Terrakube step output failed",
			"workspace",
			job.workspaceName,
			"job",
			job.jobID,
			"step",
			step.ID,
			"err",
			readErr,
		)

		return
	}

	if stepDone && raw != "" {
		streamer.finished[key] = stripANSI(raw)
	}

	end := stepFlushEnd(raw, stepDone)
	if end <= offset {
		return
	}

	chunk := raw[offset:end]
	streamer.offsets[key] = end

	cleaned := stripANSI(chunk)
	if cleaned == "" {
		return
	}

	streamer.writeStepChunk(job, step, key, cleaned)
}

func isStepDone(step jobStep, jobTerminal bool) bool {
	return jobTerminal ||
		strings.EqualFold(step.Status, stepStatusCompleted) ||
		strings.EqualFold(step.Status, stepStatusFailed)
}

func stepFlushEnd(raw string, stepDone bool) int {
	if stepDone {
		return len(raw)
	}

	lastNewline := strings.LastIndexByte(raw, streamNewlineByte)
	if lastNewline < 0 {
		return 0
	}

	return lastNewline + 1
}

func (streamer *jobStreamer) writeStepChunk(
	job trackedJob,
	step jobStep,
	key string,
	cleaned string,
) {
	if streamer.lastHeader != key {
		streamer.write(fmt.Sprintf(streamStepHeaderFmt, job.workspaceName, job.jobID, step.Name))
		streamer.lastHeader = key
	}

	if !strings.HasSuffix(cleaned, streamNewline) {
		cleaned += streamNewline
	}

	streamer.write(cleaned)
}
