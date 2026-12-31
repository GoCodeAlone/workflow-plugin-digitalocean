//go:build !linux && !darwin

package internal

import "os"

const registryPrivateSinkSupported = false

func registryPrivateOwner(os.FileInfo) bool { return false }
