package move

import (
	"os"
	"syscall"
)

// ownerOf is the user ID owning a path, -1 when it cannot be read.
func ownerOf(path string) int {
	info, err := os.Stat(path)
	if err != nil {
		return -1
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(stat.Uid)
	}
	return -1
}
