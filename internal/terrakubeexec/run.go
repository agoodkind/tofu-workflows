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

	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

const (
	configsOrigin                  = "https://github.com/agoodkind/configs"
	configsctl                     = "/usr/local/bin/configsctl"
	gitRepositorySuffix            = ".git"
	workspaceNameEnvironment       = "workspaceName"
	branchEnvironment              = "branch"
	sourceEnvironment              = "source"
	accessTokenEnvironment         = "accessToken"
	environmentAssignmentSeparator = "="
	jobDirectoryBase               = "/tmp"
	jobDirectoryPrefix             = "terrakube-configs-"
	providerLockPathSuffix         = "/.terraform.lock.hcl"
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
	progressPlanning               = "OpenTofu is planning"
	progressPlanFailed             = "OpenTofu plan failed"
	progressNoChanges              = "OpenTofu plan found no changes"
	progressApplying               = "OpenTofu is applying its saved plan"
	progressApplyFailed            = "OpenTofu apply failed"
	progressApplied                = "OpenTofu applied its saved plan"
	progressCheckingHealth         = "Checking application health after apply"
	progressHealthFailed           = "OpenTofu applied changes but application health verification failed"
	progressHealthPassed           = "Application health verification passed"
	lockTimeout                    = "-lock-timeout=5m"
	changesPending                 = 2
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
// Run verifies a promotion checkout and isolates credentials
// before running configsctl. A failed or empty plan never starts an apply.
//
// Terrakube calls Run from a repository checkout:
//
//	terrakube-configs shop/qa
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

	selected := deployment{
		selector:  args[0],
		workspace: getenv(workspaceNameEnvironment),
		branch:    getenv(branchEnvironment),
	}
	if !deploymentWorkspace.MatchString(selected.workspace) ||
		selected.branch != promotionBranchPrefix+strings.TrimSuffix(
			selected.workspace,
			deploymentWorkspaceSuffix,
		) ||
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

	if err := protectResolverProcess(); err != nil {
		return err
	}

	return deployFromCheckout(ctx, selected, origin, gitToken, environment, stdout, stderr)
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
	token string,
	workspaceEnvironment []string,
	stdout io.Writer,
	stderr io.Writer,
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
	target := checkoutTarget{
		origin: origin,
		branch: selected.branch,
		auth:   &githttp.BasicAuth{Username: gitTokenUser, Password: token},
	}
	repo, commit, err := target.open(ctx, root)
	if err != nil {
		return err
	}

	tree, readFile, err := trackedFiles(commit)
	if err != nil {
		return err
	}

	identity, err := requireEnrollment(readFile, selected)
	if err != nil {
		return err
	}

	secrets, err := resolveDeploymentSecrets(
		ctx,
		readFile,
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

	gitEnvironment := append(slices.Clone(environment), gitCredentials(origin, token)...)
	tofuEnvironment, installEnvironment := secrets.commandEnvironments(gitEnvironment, socket)

	verify := func(ctx context.Context) error {
		return target.verifyPlannedCheckout(ctx, repo, commit.Hash)
	}

	locked, err := providerLockTracked(tree, selected.selector)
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
		checkHealth:  newHealthCheck(identity.postApplyHealthURL),
		progress:     deploymentProgress(stdout, commit.Hash.String(), selected.selector),
	}

	return job.execute(ctx)
}

func trackedFiles(commit *object.Commit) (*object.Tree, trackedFileReader, error) {
	tree, err := commit.Tree()
	if err != nil {
		return nil, nil, executionError("read verified Configs tree", err)
	}

	return tree, func(path string) (string, error) { return readTrackedFile(tree, path) }, nil
}

func deploymentProgress(output io.Writer, commit, selector string) *slog.Logger {
	progress := slog.New(slog.NewTextHandler(output, nil)).With(
		logCommitField,
		commit,
		logWorkspaceField,
		selector,
	)
	progress.Info("Verified Terrakube deployment source")

	return progress
}

func providerLockTracked(tree *object.Tree, selector string) (bool, error) {
	_, err := tree.File(workspaceRootPrefix + selector + providerLockPathSuffix)
	if errors.Is(err, object.ErrFileNotFound) {
		return false, nil
	}

	if err != nil {
		return false, executionError("check tracked Configs provider lock file", err)
	}

	return true, nil
}

func removeJobDirectory(directory string) {
	if err := os.RemoveAll(directory); err != nil {
		slog.Error("Remove protected job directory", slog.Any(logErrorField, err))
	}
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
		process.Stderr = stderr

		process.Cancel = func() error { return process.Process.Signal(os.Interrupt) }
		process.WaitDelay = commandCancelGrace

		slog.Debug("Run deployment command", logCommandField, filepath.Base(task.name))

		err := process.Run()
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
	checkHealth  func(context.Context) error
	progress     *slog.Logger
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
	o.progress.InfoContext(ctx, progressPlanning)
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
		o.progress.InfoContext(ctx, progressPlanFailed)

		return executionError("plan Configs workspace", errors.Join(err, o.publishPlan()))
	}

	if logErr := o.publishPlan(); logErr != nil {
		return logErr
	}

	if !changed {
		o.progress.InfoContext(ctx, progressNoChanges)

		return nil
	}

	if err := o.verify(ctx); err != nil {
		return executionError("verify Configs source before applying its saved plan", err)
	}

	o.progress.InfoContext(ctx, progressApplying)
	if err := o.tofu(
		ctx,
		tofuApplyCommand,
		tofuDisableInputFlag,
		tofuDisableColorFlag,
		tofuAutoApproveFlag,
		lockTimeout,
		plan,
	); err != nil {
		o.progress.InfoContext(ctx, progressApplyFailed)

		return executionError("apply saved Configs plan", err)
	}

	o.progress.InfoContext(ctx, progressApplied)
	if o.checkHealth != nil {
		o.progress.InfoContext(ctx, progressCheckingHealth)
		if err := o.checkHealth(ctx); err != nil {
			o.progress.InfoContext(ctx, progressHealthFailed)

			return executionError(progressHealthFailed, err)
		}

		o.progress.InfoContext(ctx, progressHealthPassed)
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

	_, err = io.Copy(output, file)
	if err := errors.Join(err, file.Close()); err != nil {
		return executionError("publish redacted Configs plan log", err)
	}

	return nil
}

var (
	errMissingPlanLog     = errors.New("expected one redacted Configs plan log")
	errUnsupportedProcess = errors.New("unsupported executor process")
	errSelectorRequired   = errors.New("provide one enrolled Configs workspace selector")
	errWorkspaceAndBranch = errors.New(
		"select an enrolled Terrakube deployment workspace and its promotion branch",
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
