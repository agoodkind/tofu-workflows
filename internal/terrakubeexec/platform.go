//go:build !linux

package terrakubeexec

import "errors"

var errLinuxRequired = errors.New("run trusted Configs deployments on a Linux Terrakube executor")

func protectResolverProcess() error {
	return errLinuxRequired
}
