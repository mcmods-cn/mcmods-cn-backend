//go:build !windows

package httpapi

import "os"

func newLogStage(root string) (string, error) {
	return os.MkdirTemp(root, "mcmods-sanitized-log-batch-")
}

func privateLogStage(_ string, info os.FileInfo) bool {
	return info.Mode().Perm()&0077 == 0
}
