//go:build linux || darwin

package internal

import (
	"os"
	"syscall"
)

const registryPrivateSinkSupported = true

func registryPrivateOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat != nil && stat.Uid == uint32(os.Geteuid())
}
