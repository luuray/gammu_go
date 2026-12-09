//go:build !unix

package worker

import "os"

func nodeIdentityFromFileInfo(info os.FileInfo) NodeIdentity {
	return NodeIdentity{
		Ino: uint64(info.ModTime().UnixNano()),
	}
}
