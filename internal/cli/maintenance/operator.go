package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type executable string

const (
	healthTimeout            = "--timeout=60s"
	kubeTool      executable = "kubectl"
	tkTool        executable = "terrakube"
	gate                     = "terrakube-maintenance"
	canary                   = "maintenance-canary"
	draining                 = "draining"
	paused                   = "paused"
	verifying                = "verifying"
	verified                 = "verified"
)

type tool func(context.Context, string, ...string) ([]byte, error)

func runTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	var cmd *exec.Cmd
	switch executable(name) {
	case kubeTool:
		cmd = exec.CommandContext(ctx, "kubectl", args...)
	case tkTool:
		cmd = exec.CommandContext(ctx, "terrakube", args...)
	default:
		return nil, errUnsupportedTool
	}

	result, err := cmd.Output()
	if err != nil {
		slog.WarnContext(ctx, "Maintenance tool failed", "tool", name, "err", err)
	}

	return result, errors.Join(err)
}

type session struct {
	run     func(string, ...string) ([]byte, error)
	out     io.Writer
	data    map[string]string
	version string
}

func (sessionState *session) kube(args ...string) ([]byte, error) {
	namespace := "terrakube"
	if len(args) >= 2 && args[0] == "-n" {
		namespace = args[1]
		args = args[2:]
	}

	return sessionState.run(

		"kubectl",
		append([]string{"--context", sessionState.data["context"], "-n", namespace}, args...)...,
	)
}

func (sessionState *session) read() (map[string]string, error) {
	raw, err := sessionState.kube("get", "configmap", gate, "-o", "json")
	if err != nil {
		return nil, err
	}

	var record struct {
		Metadata struct {
			Version string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if json.Unmarshal(raw, &record) != nil || record.Metadata.Version == "" {
		return nil, errReadGate
	}

	sessionState.version = record.Metadata.Version

	return record.Data, nil
}

func (sessionState *session) save(data map[string]string) error {
	var payload struct {
		Metadata struct {
			Version string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	payload.Metadata.Version = sessionState.version
	payload.Data = data
	patch, err := json.Marshal(payload)
	if err != nil {
		slog.Error("Cannot encode the maintenance record", "err", err)

		return errors.Join(errRecordPath, err)
	}

	_, err = sessionState.kube("patch", "configmap", gate, "--type=merge", "-p", string(patch))

	return err
}

func (sessionState *session) active() ([]string, error) {
	var ids []string

	for _, status := range []string{"queue", "running", "waitingApproval", "approved"} {
		raw, err := sessionState.run(

			"terrakube",
			"job",
			"list",
			"-o",
			sessionState.data["organization"],
			"--status",
			status,
			"--output",
			"json",
		)
		if err != nil {
			return nil, err
		}

		var jobs []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &jobs) != nil || jobs == nil {
			return nil, errJobList
		}

		for _, job := range jobs {
			if _, err := strconv.ParseUint(job.ID, 10, 64); err != nil {
				return nil, errJobList
			}

			ids = append(ids, job.ID)
		}
	}

	raw, err := sessionState.kube("get", "jobs", "-o", "json")
	if err != nil {
		return nil, err
	}

	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil || list.Items == nil {
		return nil, errKubeList
	}

	for _, item := range list.Items {
		finished := false

		for _, condition := range item.Status.Conditions {
			if condition.Status == "True" &&
				(condition.Type == "Complete" || condition.Type == "Failed") {
				finished = true
			}
		}

		if finished {
			continue
		}

		parts := strings.Split(item.Metadata.Name, "-")
		if len(parts) != 3 || parts[0] != "job" {
			return nil, errActiveJob
		}

		ids = append(ids, parts[1])
	}

	slices.Sort(ids)

	return slices.Compact(ids), nil
}

func (sessionState *session) drain() error {
	ids, err := sessionState.active()
	if err != nil {
		return err
	}

	if sessionState.data["phase"] == "" {
		sessionState.data["phase"] = draining
		sessionState.data["allowed"] = strings.Join(ids, ",")
		if err := sessionState.save(sessionState.data); err != nil {
			return err
		}

		fmt.Fprintln(
			sessionState.out,
			"New runs must wait. Check status and repeat begin after active runs finish.",
		)

		return nil
	}

	if sessionState.data["phase"] != draining {
		return errPhase
	}

	if len(ids) > 0 {
		fmt.Fprintf(
			sessionState.out,
			"Wait for Terrakube runs %s to finish. Repeat begin.\n",
			strings.Join(ids, ", "),
		)

		return nil
	}

	if err := sessionState.probe(); err != nil {
		return err
	}

	sessionState.data["phase"] = paused
	sessionState.data["allowed"] = ""
	if err := sessionState.save(sessionState.data); err != nil {
		return err
	}

	fmt.Fprintln(
		sessionState.out,
		"Active runs finished. Complete maintenance outside Terrakube and run verify.",
	)

	return nil
}

func (sessionState *session) probe() error {
	_, err := sessionState.kube(
		"create",
		"job",
		"maintenance-probe",
		"--dry-run=server",
		"--image=ghcr.io/agoodkind/tofu-workflows-terrakube-executor:latest",
		"--",
		"tofu",
		"version",
	)
	failure, ok := errors.AsType[*exec.ExitError](err)
	if !ok ||
		!strings.Contains(
			string(failure.Stderr),
			"exceeded quota for new Jobs during operator maintenance",
		) {
		return errProbe
	}

	return nil
}

func (sessionState *session) health() error {
	for _, args := range [][]string{
		{"wait", "--for=condition=Ready", "nodes", "--all", healthTimeout},
		{"rollout", "status", "deployment/terrakube-api", healthTimeout},
		{"rollout", "status", "statefulset/terrakube-postgres", healthTimeout},
		{"-n", "secrets", "wait", "--for=condition=Ready", "pod/secrets-0", healthTimeout},
	} {
		if _, err := sessionState.kube(args...); err != nil {
			return err
		}
	}

	ids, err := sessionState.active()
	if err != nil {
		return err
	}

	if len(ids) > 0 {
		slog.Warn("Wait for active runs to finish", "runs", ids)

		return errActiveRuns
	}

	return sessionState.probe()
}

func (sessionState *session) verify() error {
	if sessionState.data["phase"] != paused && sessionState.data["phase"] != verifying {
		return errNotPaused
	}

	if err := sessionState.health(); err != nil {
		return err
	}

	if os.Getenv("TERRAKUBE_VERIFIED_CHANGE") != sessionState.data["change"] {
		return errAttestation
	}

	sessionState.data["phase"] = verifying
	if err := sessionState.save(sessionState.data); err != nil {
		return err
	}

	raw, err := sessionState.read()
	if err != nil {
		return err
	}

	if raw["owner"] != sessionState.data["owner"] || raw["phase"] != verifying {
		return errChanged
	}

	if _, err = sessionState.kube(
		"create",
		"job",
		canary,
		"--image=ghcr.io/agoodkind/tofu-workflows-terrakube-executor:latest",
		"--",
		"/usr/local/bin/tofu",
		"version",
	); err != nil {
		return err
	}

	if _, err = sessionState.kube(
		"wait",
		"--for=condition=complete",
		"job/"+canary,
		"--timeout=120s",
	); err != nil {
		return err
	}

	if _, err = sessionState.kube("delete", "job", canary); err != nil {
		return err
	}

	sessionState.data["phase"] = verified

	return sessionState.save(sessionState.data)
}

func operate(ctx context.Context, verb operation, path string, out io.Writer, run tool) error {
	if !filepath.IsAbs(path) {
		return errAbsolute
	}

	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		slog.ErrorContext(ctx, "Cannot open the maintenance directory", "err", err)

		return errors.Join(errRecordPath, err)
	}
	defer root.Close()
	name := filepath.Base(path)
	sessionData, err := readSession(root, name, verb)
	if err != nil {
		return err
	}

	sessionState := session{
		run:  func(bin string, args ...string) ([]byte, error) { return run(ctx, bin, args...) },
		out:  out,
		data: sessionData,
	}
	fmt.Fprintf(
		out,
		"Operator %s started maintenance for %s at %s.\n",
		sessionData["owner"],
		sessionData["change"],
		sessionData["started"],
	)
	current, err := sessionState.read()
	if err != nil {
		return err
	}

	if current["owner"] != "" {
		for key, value := range sessionData {
			if current[key] != value {
				return errConflict
			}
		}

		sessionState.data = current
	} else if verb != begin {
		return errInactive
	}

	switch verb {
	case begin:
		return sessionState.drain()
	case statusCommand:
		fmt.Fprintf(out, "Maintenance phase: %s.\n", current["phase"])
		ids, activeErr := sessionState.active()
		if activeErr != nil {
			return activeErr
		}

		fmt.Fprintf(out, "Active run IDs: %v.\n", ids)

		return nil
	case verify:
		return sessionState.verify()
	case resume:
		if current["phase"] != verified {
			return errUnverified
		}

		if err = sessionState.health(); err != nil {
			return err
		}

		if err = sessionState.save(nil); err != nil {
			return err
		}

		if err := root.Remove(name); err != nil {
			slog.ErrorContext(ctx, "Remove the local maintenance record", "err", err)

			return errors.Join(errRecordPath, err)
		}

		return nil
	default:
		return errOperation
	}
}

func readSession(root *os.Root, name string, verb operation) (map[string]string, error) {
	sessionData := map[string]string{}
	raw, err := root.ReadFile(name)
	switch {
	case errors.Is(err, os.ErrNotExist) && verb == begin:
		return newSession(root, name)
	case err != nil:
		slog.Error("Cannot read the operator record", "err", err)

		return nil, errors.Join(errRecordPath, err)
	case json.Unmarshal(
		raw,
		&sessionData,
	) != nil || sessionData["context"] == "" || sessionData["change"] == "" ||
		sessionData["owner"] == "" || sessionData["organization"] == "":
		return nil, errInvalidSession
	}

	return sessionData, nil
}

func newSession(root *os.Root, name string) (map[string]string, error) {
	sessionData := map[string]string{}

	for _, key := range []string{"owner", "organization", "context", "change"} {
		value := os.Getenv("TERRAKUBE_MAINTENANCE_" + strings.ToUpper(key))
		if value == "" {
			return nil, errInputs
		}

		sessionData[key] = value
	}

	sessionData["started"] = time.Now().UTC().Format(time.RFC3339)
	file, openErr := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if openErr != nil {
		slog.Error("Cannot create the operator record", "err", openErr)

		return nil, errors.Join(errRecordPath, openErr)
	}

	if err := errors.Join(json.NewEncoder(file).Encode(sessionData), file.Close()); err != nil {
		return nil, err
	}

	return sessionData, nil
}

var (
	errUnsupportedTool = errors.New("unsupported maintenance tool")
	errReadGate        = errors.New("cannot read the maintenance record")
	errJobList         = errors.New("cannot establish which Terrakube jobs are active")
	errKubeList        = errors.New("cannot establish which Kubernetes Jobs are active")
	errActiveJob       = errors.New("inspect unfinished Kubernetes Jobs before maintenance")
	errPhase           = errors.New("check maintenance status before continuing")
	errProbe           = errors.New(
		"the cluster did not confirm the maintenance pause. Do not stop any machines",
	)
	errActiveRuns  = errors.New("wait for active runs to finish")
	errNotPaused   = errors.New("finish draining before verification")
	errAttestation = errors.New(
		"verify VM power, memory and state, then set TERRAKUBE_VERIFIED_CHANGE",
	)
	errChanged        = errors.New("maintenance ownership changed")
	errAbsolute       = errors.New("use an absolute path for the maintenance record")
	errConflict       = errors.New("another operator owns the maintenance pause")
	errInactive       = errors.New("the cluster does not confirm this maintenance pause")
	errUnverified     = errors.New("verify recovery before resuming")
	errOperation      = errors.New("unknown maintenance operation")
	errInvalidSession = errors.New("invalid operator record")
	errInputs         = errors.New("set the maintenance owner, organization, context and change")
)
