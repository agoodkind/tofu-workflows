// Package terrakubeexec deploys promoted Configs revisions.
package terrakubeexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	configsOrigin                  = "https://github.com/agoodkind/configs"
	configsctl                     = "/usr/local/bin/configsctl"
	gitPath                        = "/usr/bin/git"
	gitRepositorySuffix            = ".git"
	workspaceNameEnvironment       = "workspaceName"
	branchEnvironment              = "branch"
	sourceEnvironment              = "source"
	accessTokenEnvironment         = "accessToken"
	jobIDEnvironment               = "jobId"
	workspaceIDEnvironment         = "workspaceId"
	environmentAssignmentSeparator = "="
	jobDirectoryBase               = "/tmp"
	jobDirectoryPrefix             = "terrakube-configs-"
	providerLockPathSuffix         = "/.terraform.lock.hcl"
	gitListFilesCommand            = "ls-files"
	gitArgumentsEnd                = "--"
	gitErrorOperationPrefix        = "git "
	providersCommand               = "providers"
	providerInstallCommand         = "install"
	tofuCommand                    = "tofu"
	tofuInitCommand                = "init"
	tofuPlanCommand                = "plan"
	tofuApplyCommand               = "apply"
	tofuDisableInputFlag           = "-input=false"
	tofuDisableColorFlag           = "-no-color"
	tofuReadOnlyLockfileFlag       = "-lockfile=readonly"
	tofuDetailedExitCodeFlag       = "-detailed-exitcode"
	tofuPlanOutputPrefix           = "-out="
	tofuAutoApproveFlag            = "-auto-approve"
	planFilename                   = "deployment.tfplan"
	planLogDirectory               = "configs-runs"
	planLogPattern                 = "tofu-plan-*.log"
	logErrorField                  = "err"
	logCommitField                 = "commit"
	logWorkspaceField              = "workspace"
	logCommandField                = "command"
	logFilesField                  = "files"
	logOperationField              = "operation"
	lockTimeout                    = "-lock-timeout=5m"
	changesPending                 = 2
	planFailed                     = 1
	selectorArgumentCount          = 1
	expectedPlanLogCount           = 1
	commandCancelGrace             = 15 * time.Second
)

type deployment struct {
	selector  string
	workspace string
	branch    string
}

type command struct {
	name   string
	args   []string
	input  io.Reader
	output io.Writer
}

type commandRunner func(context.Context, command) error

// Run applies a saved plan for a matching deployment target.
//
// Run verifies promoted revisions and isolates credentials
// before running configsctl. A failed or empty plan never starts an apply.
//
// Terrakube calls Run from a repository checkout:
//
//	terrakube-configs suburban/tack-qa
func Run(
	ctx context.Context,
	args []string,
	environment []string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	if len(args) != selectorArgumentCount {
		return errSelectorRequired
	}

	getenv := func(name string) string {
		return environmentValue(environment, name)
	}

	selected := deployment{selector: args[0], workspace: getenv(workspaceNameEnvironment)}
	if !deploymentWorkspace.MatchString(selected.workspace) {
		return errWorkspaceAndBranch
	}

	selected.branch = getenv(branchEnvironment)
	if !promotionBranch.MatchString(selected.branch) ||
		!workspaceSelector.MatchString(selected.selector) {
		return errWorkspaceAndBranch
	}

	origin := getenv(sourceEnvironment)
	if origin != configsOrigin && origin != configsOrigin+gitRepositorySuffix {
		return errUntrustedSource
	}

	gitToken := getenv(accessTokenEnvironment)
	if gitToken == "" {
		return errMissingVCSReadToken
	}

	receipt := deploymentReceipt{
		Version:     receiptVersion,
		JobID:       getenv(jobIDEnvironment),
		WorkspaceID: getenv(workspaceIDEnvironment),
		Outcome:     planFailedOutcome,
	}
	if !jobIDPattern.MatchString(receipt.JobID) ||
		!workspaceIDPattern.MatchString(receipt.WorkspaceID) {
		return errMissingJobIdentity
	}

	if err := protectResolverProcess(); err != nil {
		return err
	}

	return deployFromCheckout(ctx, selected, origin, gitToken, environment, stdout, stderr, receipt)
}

func environmentValue(environment []string, name string) string {
	prefix := name + environmentAssignmentSeparator

	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, prefix); ok {
			return value
		}
	}

	return ""
}

func deployFromCheckout(
	ctx context.Context,
	selected deployment,
	origin string,
	gitToken string,
	workspaceEnvironment []string,
	stdout io.Writer,
	stderr io.Writer,
	receipt deploymentReceipt,
) error {
	root, err := os.Getwd()
	if err != nil {
		return executionError("locate Terrakube checkout", err)
	}

	private, err := os.MkdirTemp(jobDirectoryBase, jobDirectoryPrefix)
	if err != nil {
		return executionError("create private job directory", err)
	}

	defer removeJobDirectory(private)

	paths, err := prepareDirectories(private)
	if err != nil {
		return err
	}

	environment := isolatedEnvironment(paths)
	gitEnvironment := append(slices.Clone(environment), gitCredentials(origin, gitToken)...)
	git := runner(root, gitEnvironment, stderr)
	commit, err := prepareCheckout(ctx, git, origin, selected.branch, root)
	if err != nil {
		return err
	}

	identity, err := requireEnrollment(ctx, git, commit, selected)
	if err != nil {
		return err
	}

	secrets, err := resolveDeploymentSecrets(
		ctx,
		git,
		commit,
		identity,
		workspaceEnvironment,
		func(dir string, values []string) commandRunner { return runner(dir, values, nil) },
		paths.root,
		environment,
	)
	if err != nil {
		return err
	}

	socket, stopAgent, err := prepareSSH(
		ctx,
		paths.root,
		environment,
		paths,
		secrets.sshPrivateKey,
		secrets.knownHosts,
	)
	if err != nil {
		return err
	}
	defer stopAgent()

	tofuEnvironment, installEnvironment := secrets.commandEnvironments(gitEnvironment, socket)

	receipt.CommitID = commit
	slog.Info(
		"Verified Terrakube deployment source",
		logCommitField,
		commit,
		logWorkspaceField,
		selected.selector,
	)

	verify := func(ctx context.Context) error {
		return verifyPlannedCheckout(ctx, git, origin, selected.branch, commit)
	}

	locked, err := providerLockTracked(ctx, git, selected.selector)
	if err != nil {
		return err
	}

	job := operation{
		selected:     selected,
		paths:        paths,
		initReadOnly: locked,
		run:          runner(root, tofuEnvironment, stderr),
		install:      runner(root, installEnvironment, stderr),
		verify:       verify,
		output:       stdout,
		publishPlan:  func() error { return publishPlanLog(paths.tmp, stdout) },
		failPlan:     func() error { return receipt.write(stdout) },
	}

	return job.execute(ctx)
}

func providerLockTracked(ctx context.Context, git commandRunner, selector string) (bool, error) {
	lockFile, err := gitOutput(
		ctx,
		git,
		gitListFilesCommand,
		gitArgumentsEnd,
		workspaceRootPrefix+selector+providerLockPathSuffix,
	)

	return lockFile != "", err
}

func removeJobDirectory(directory string) {
	if err := os.RemoveAll(directory); err != nil {
		slog.Error("Remove protected job directory", slog.Any(logErrorField, err))
	}
}

func prepareCheckout(
	ctx context.Context,
	git commandRunner,
	origin string,
	branch string,
	root string,
) (string, error) {
	commit, err := verifyCheckout(ctx, git, origin, branch)
	if err != nil {
		return "", err
	}

	if err := excludeExecutorFiles(root); err != nil {
		return "", err
	}

	return commit, requireCleanCheckout(ctx, git)
}

type processStatusError int

func (code processStatusError) Error() string {
	return fmt.Sprintf("exited with status %d", code)
}

func runner(directory string, environment []string, stderr io.Writer) commandRunner {
	return func(ctx context.Context, task command) error {
		var process *exec.Cmd
		switch task.name {
		case configsctl:
			process = exec.CommandContext(ctx, configsctl)
		case opCLI:
			process = exec.CommandContext(ctx, opCLI)
		case gitPath:
			process = exec.CommandContext(ctx, gitPath)
		case sshAgentPath:
			process = exec.CommandContext(ctx, sshAgentPath)
		case sshAddPath:
			process = exec.CommandContext(ctx, sshAddPath)
		default:
			return errUnsupportedProcess
		}

		process.Args = append(process.Args, task.args...)

		process.Dir = directory
		process.Env = environment

		process.Stdin = task.input
		process.Stdout = task.output
		var guardedOutput, guardedError subprocessOutput
		if task.name == configsctl && task.output != nil {
			guardedOutput.destination = task.output
			process.Stdout = &guardedOutput
		}

		if stderr != nil {
			guardedError.destination = stderr
			process.Stderr = &guardedError
		}

		process.Cancel = func() error { return process.Process.Signal(os.Interrupt) }
		process.WaitDelay = commandCancelGrace

		slog.Debug("Run deployment command", logCommandField, filepath.Base(task.name))

		err := errors.Join(process.Run(), guardedOutput.finish(), guardedError.finish())
		if err != nil {
			if exited, ok := errors.AsType[*exec.ExitError](err); ok {
				return processStatusError(exited.ExitCode())
			}

			return executionError(filepath.Base(task.name), err)
		}

		return nil
	}
}

type operation struct {
	selected     deployment
	paths        jobPaths
	initReadOnly bool
	run          commandRunner
	install      commandRunner
	verify       func(context.Context) error
	output       io.Writer
	publishPlan  func() error
	failPlan     func() error
}

func (o operation) execute(ctx context.Context) error {
	if err := o.install(
		ctx,
		command{
			name:   configsctl,
			args:   []string{providersCommand, providerInstallCommand},
			output: o.output,
		},
	); err != nil {
		return executionError("install Configs providers", err)
	}

	init := []string{tofuInitCommand, tofuDisableInputFlag, tofuDisableColorFlag}
	if o.initReadOnly {
		init = append(init, tofuReadOnlyLockfileFlag)
	}

	if err := o.tofu(ctx, init...); err != nil {
		return executionError("initialize Configs workspace", err)
	}

	plan := filepath.Join(o.paths.root, planFilename)
	err := o.tofu(
		ctx,
		tofuPlanCommand,
		tofuDisableInputFlag,
		tofuDisableColorFlag,
		lockTimeout,
		tofuDetailedExitCodeFlag,
		tofuPlanOutputPrefix+plan,
	)
	changed := errors.Is(err, processStatusError(changesPending))
	if err != nil && !changed {
		result := errors.Join(executionError("plan Configs workspace", err), o.publishPlan())
		if ctx.Err() == nil && errors.Is(err, processStatusError(planFailed)) {
			result = errors.Join(result, o.failPlan())
		}

		return result
	}

	if logErr := o.publishPlan(); logErr != nil {
		return logErr
	}

	if !changed {
		return nil
	}

	if err := o.verify(ctx); err != nil {
		return executionError("verify Configs source before applying its saved plan", err)
	}

	if err := o.tofu(
		ctx,
		tofuApplyCommand,
		tofuDisableInputFlag,
		tofuDisableColorFlag,
		tofuAutoApproveFlag,
		lockTimeout,
		plan,
	); err != nil {
		return executionError("apply saved Configs plan", err)
	}

	return nil
}

func (o operation) tofu(ctx context.Context, arguments ...string) error {
	return o.run(
		ctx,
		command{
			name:   configsctl,
			args:   append([]string{tofuCommand, o.selected.selector}, arguments...),
			output: o.output,
		},
	)
}

func publishPlanLog(tmp string, output io.Writer) error {
	files, err := filepath.Glob(filepath.Join(tmp, planLogDirectory, planLogPattern))
	if err != nil {
		return executionError("locate redacted plan log", err)
	}

	if len(files) != expectedPlanLogCount {
		slog.Error(
			"Expected one redacted Configs plan log",
			slog.Int(logFilesField, len(files)),
			slog.Any(logErrorField, errMissingPlanLog),
		)

		return errMissingPlanLog
	}

	file, err := os.Open(files[0])
	if err != nil {
		return executionError("open redacted Configs plan log", err)
	}

	guarded := &subprocessOutput{destination: output}
	_, err = io.Copy(guarded, file)
	if err := errors.Join(err, file.Close(), guarded.finish()); err != nil {
		return executionError("publish redacted Configs plan log", err)
	}

	return nil
}

func gitOutput(ctx context.Context, git commandRunner, arguments ...string) (string, error) {
	var output strings.Builder
	if err := git(
		ctx,
		command{name: gitPath, args: arguments, output: &output},
	); err != nil {
		return "", executionError(gitErrorOperationPrefix+arguments[0], err)
	}

	return strings.TrimSpace(output.String()), nil
}

var (
	errMissingJobIdentity = errors.New("exact Terrakube job and workspace identity is required")
	errMissingPlanLog     = errors.New("expected one redacted Configs plan log")
	errUnsupportedProcess = errors.New("unsupported executor process")
	errSelectorRequired   = errors.New("provide one enrolled Configs workspace selector")
	errWorkspaceAndBranch = errors.New(
		"configured workspace and promotion branch do not match Terrakube deployment template",
	)
	errUntrustedSource     = errors.New("select trusted Configs repository as Terrakube source")
	errMissingVCSReadToken = errors.New("provide a Configs VCS read token")
	errCheckoutChanged     = errors.New("checkout changed after planning")
)

func executionError(operation string, err error) error {
	slog.Error(
		"Terrakube deployment operation failed",
		slog.String(logOperationField, operation),
		slog.Any(logErrorField, err),
	)

	return fmt.Errorf("%s: %w", operation, err)
}
