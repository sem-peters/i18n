package reference

import (
	"fmt"
	"syscall"
)

// diskUsage returns the total and free bytes of the filesystem containing path.
func diskUsage(path string) (total, free uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, fmt.Errorf("reference: statfs %q: %w", path, err)
	}
	blockSize := uint64(stat.Bsize)
	total = stat.Blocks * blockSize
	free = stat.Bavail * blockSize
	return total, free, nil
}
