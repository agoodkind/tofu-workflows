package terrakubeexec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
)

const (
	receiptPrefix         = "TERRAKUBE_DEPLOYMENT_RESULT "
	receiptVersion        = 1
	planFailedOutcome     = "plan_failed"
	receiptLineFormat     = "%s%s\n"
	outputLineSeparators  = "\r\n"
	subprocessLinePrefix  = "| "
	jobIDExpression       = "^[1-9][0-9]*$"
	workspaceIDExpression = "^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$"
)

type deploymentReceipt struct {
	Version     int    `json:"version"`
	JobID       string `json:"job_id"`
	WorkspaceID string `json:"workspace_id"`
	CommitID    string `json:"commit_id"`
	Outcome     string `json:"outcome"`
}

var (
	jobIDPattern       = regexp.MustCompile(jobIDExpression)
	workspaceIDPattern = regexp.MustCompile(workspaceIDExpression)
)

func (r deploymentReceipt) write(output io.Writer) error {
	body, err := json.Marshal(r)
	if err != nil {
		return executionError("encode the Terrakube deployment result", err)
	}

	if _, err := fmt.Fprintf(output, receiptLineFormat, receiptPrefix, body); err != nil {
		return executionError("write the Terrakube deployment result", err)
	}

	return nil
}

type subprocessOutput struct {
	destination io.Writer
	midline     bool
}

func (output *subprocessOutput) Write(data []byte) (int, error) {
	var written int

	for len(data) != 0 {
		end := bytes.IndexAny(data, outputLineSeparators)
		length := len(data)
		if end >= 0 {
			length = end + 1
		}

		if !output.midline && end != 0 {
			if _, err := io.WriteString(output.destination, subprocessLinePrefix); err != nil {
				return written, fmt.Errorf("write subprocess output: %w", err)
			}
		}

		count, err := output.destination.Write(data[:length])
		written += count
		if err != nil {
			return written, fmt.Errorf("write subprocess output: %w", err)
		}

		if count != length {
			return written, io.ErrShortWrite
		}

		output.midline = end < 0
		data = data[length:]
	}

	return written, nil
}

func (output *subprocessOutput) finish() error {
	if !output.midline {
		return nil
	}

	if _, err := io.WriteString(output.destination, lineSeparator); err != nil {
		return executionError("finish subprocess output", err)
	}

	return nil
}
