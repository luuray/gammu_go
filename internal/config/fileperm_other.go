//go:build !unix

package config

import "os"

func preserveOwnership(string, os.FileInfo, string) {}
