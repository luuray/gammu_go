//go:build unix

package config

import (
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// preserveOwnership keeps existing file uid/gid (e.g. root:gammu-smsd from .deb install),
// or assigns root:gammu-smsd / parent-dir group when running as root on a new file.
func preserveOwnership(path string, origInfo os.FileInfo, parentDir string) {
	if origInfo != nil {
		if st, ok := origInfo.Sys().(*syscall.Stat_t); ok {
			_ = os.Chown(path, int(st.Uid), int(st.Gid))
			return
		}
	}
	if os.Geteuid() != 0 {
		return
	}
	if grp, err := user.LookupGroup("gammu-smsd"); err == nil {
		if gid, err := strconv.Atoi(grp.Gid); err == nil {
			_ = os.Chown(path, 0, gid)
			return
		}
	}
	if dirInfo, err := os.Stat(parentDir); err == nil {
		if st, ok := dirInfo.Sys().(*syscall.Stat_t); ok {
			_ = os.Chown(path, int(st.Uid), int(st.Gid))
		}
	}
}
