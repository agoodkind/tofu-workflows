package terrakubeexec

import "syscall"

const (
	prSetDumpable      = 4
	processNotDumpable = 0
)

// Disable access by processes with a matching user ID to initial environment
// values in Linux procfs.
func protectResolverProcess() error {
	_, _, errno := syscall.RawSyscall6(
		syscall.SYS_PRCTL,
		prSetDumpable,
		processNotDumpable,
		0,
		0,
		0,
		0,
	)
	if errno != 0 {
		return executionError("protect workspace 1Password token from subprocesses", errno)
	}

	return nil
}
