package worker

import "os"

// NodeIdentity uniquely identifies the underlying OS device node (major/minor device + inode).
// If a USB serial adapter drops and re-enumerates (even under the same /dev/ttyUSB0 or
// /dev/serial/by-id/... symlink), its NodeIdentity changes, enabling instant disconnect detection.
type NodeIdentity struct {
	Dev uint64
	Ino uint64
}

// NodeInspector inspects a TTY path and returns its underlying NodeIdentity.
type NodeInspector func(path string) (NodeIdentity, error)

// DefaultNodeInspector uses os.Stat (following symlinks such as /dev/serial/by-id/*)
// to verify the device node exists and extract its (Dev, Ino) identity.
func DefaultNodeInspector(path string) (NodeIdentity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return NodeIdentity{}, err
	}
	return nodeIdentityFromFileInfo(info), nil
}
