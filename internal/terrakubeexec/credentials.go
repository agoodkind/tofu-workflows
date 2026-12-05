package terrakubeexec

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	privateDirectoryMode        = 0o700
	homeDirectory               = "home"
	temporaryDirectory          = "tmp"
	sshDirectory                = ".ssh"
	cacheDirectory              = ".cache"
	knownHostsFilename          = "known_hosts"
	agentSocketFilename         = "agent.sock"
	isolatedPathAssignment      = "PATH=/usr/local/bin:/usr/bin:/bin"
	homeEnvironmentPrefix       = "HOME="
	temporaryEnvironmentPrefix  = "TMPDIR="
	cacheEnvironmentPrefix      = "XDG_CACHE_HOME="
	gitGlobalConfigAssignment   = "GIT_CONFIG_GLOBAL=/dev/null"
	gitSystemConfigAssignment   = "GIT_CONFIG_NOSYSTEM=1"
	gitTerminalPromptAssignment = "GIT_TERMINAL_PROMPT=0"
	gitTokenUser                = "x-access-token"
	gitTokenPrefix              = gitTokenUser + ":"
	gitConfigCountAssignment    = "GIT_CONFIG_COUNT=2"
	gitHeaderKeyPrefix          = "GIT_CONFIG_KEY_0=http."
	gitHeaderKeySuffix          = ".extraHeader"
	gitAuthorizationPrefix      = "GIT_CONFIG_VALUE_0=Authorization: Basic "
	gitRedirectKeyAssignment    = "GIT_CONFIG_KEY_1=http.followRedirects"
	gitRedirectValueAssignment  = "GIT_CONFIG_VALUE_1=false"
	sshAgentPath                = "/usr/bin/ssh-agent"
	sshAgentShellFlag           = "-s"
	sshAgentSocketFlag          = "-a"
	sshSocketEnvironmentPrefix  = "SSH_AUTH_SOCK="
	sshAddPath                  = "/usr/bin/ssh-add"
	sshAddStdinArgument         = "-"
	sshAgentPIDPrefix           = "SSH_AGENT_PID="
	shellStatementSeparator     = ";"
	lineSeparator               = "\n"
	privateMode                 = 0o600
	firstSignalablePID          = 2
)

type jobPaths struct {
	root string
	home string
	tmp  string
}

func prepareDirectories(root string) (jobPaths, error) {
	paths := jobPaths{
		root: root,
		home: filepath.Join(root, homeDirectory),
		tmp:  filepath.Join(root, temporaryDirectory),
	}
	for _, directory := range []string{
		paths.tmp,
		filepath.Join(paths.home, sshDirectory),
		filepath.Join(paths.home, cacheDirectory),
	} {
		if err := os.MkdirAll(directory, privateDirectoryMode); err != nil {
			return jobPaths{}, executionError("create protected job directory", err)
		}
	}

	return paths, nil
}

func isolatedEnvironment(paths jobPaths) []string {
	return []string{
		isolatedPathAssignment,
		homeEnvironmentPrefix + paths.home,
		temporaryEnvironmentPrefix + paths.tmp,
		cacheEnvironmentPrefix + filepath.Join(paths.home, cacheDirectory),
		gitGlobalConfigAssignment,
		gitSystemConfigAssignment,
		gitTerminalPromptAssignment,
	}
}

func gitCredentials(origin, gitToken string) []string {
	authorization := base64.StdEncoding.EncodeToString([]byte(gitTokenPrefix + gitToken))

	return []string{
		gitConfigCountAssignment,
		gitHeaderKeyPrefix + origin + gitHeaderKeySuffix,
		gitAuthorizationPrefix + authorization,
		gitRedirectKeyAssignment,
		gitRedirectValueAssignment,
	}
}

func prepareSSH(
	ctx context.Context,
	dir string,
	environment []string,
	paths jobPaths,
	key string,
	knownHosts string,
) (string, func(), error) {
	slog.DebugContext(ctx, "Prepare isolated SSH credentials")

	if err := os.WriteFile(
		filepath.Join(paths.home, sshDirectory, knownHostsFilename),
		[]byte(knownHosts),
		privateMode,
	); err != nil {
		return "", nil, executionError("write protected SSH known hosts file", err)
	}

	socket := filepath.Join(paths.root, agentSocketFilename)
	var response strings.Builder
	start := runner(dir, environment, nil)
	if err := start(
		ctx,
		command{
			name:   sshAgentPath,
			args:   []string{sshAgentShellFlag, sshAgentSocketFlag, socket},
			output: &response,
		},
	); err != nil {
		return "", nil, executionError("start private SSH agent", err)
	}

	pid := agentPID(response.String())
	if pid < firstSignalablePID {
		return "", nil, errMissingSSHAgentPID
	}

	stop := func() {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	add := runner(dir, append(environment, sshSocketEnvironmentPrefix+socket), nil)
	if err := add(
		ctx,
		command{
			name:  sshAddPath,
			args:  []string{sshAddStdinArgument},
			input: strings.NewReader(key + lineSeparator),
		},
	); err != nil {
		stop()

		return "", nil, executionError("load workspace SSH identity", err)
	}

	return socket, stop, nil
}

func agentPID(response string) int {
	for line := range strings.SplitSeq(response, lineSeparator) {
		value, ok := strings.CutPrefix(line, sshAgentPIDPrefix)
		if ok {
			value, _, _ = strings.Cut(value, shellStatementSeparator)
			pid, err := strconv.Atoi(value)
			if err == nil {
				return pid
			}
		}
	}

	return 0
}

var errMissingSSHAgentPID = errors.New("SSH agent did not report its process ID")
