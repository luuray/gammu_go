//go:build unix

package worker

import (
	"os"
	"syscall"
)

func nodeIdentityFromFileInfo(info os.FileInfo) NodeIdentity {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return NodeIdentity{
			Dev: uint64(st.Dev),
			Ino: uint64(st.Ino),
		}
	}
	return NodeIdentity{}
}
