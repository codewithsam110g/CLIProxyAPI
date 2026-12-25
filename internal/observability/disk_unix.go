//go:build unix

package observability

import (
	"fmt"
	"syscall"
)

func freeDiskBytes(path string) (uint64, error) {
	if path == "" {
		path = DefaultDiskCheckPath
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("statfs %q: %w", path, err)
	}
	if stat.Bavail <= 0 || stat.Bsize <= 0 {
		return 0, nil
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}
