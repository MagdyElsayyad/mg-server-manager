package dbbackup

import (
	"os"
	"syscall"
)

// diskOf returns which filesystem path is on and how much of it is free.
func diskOf(path string) (dev uint64, free int64, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0, false
	}
	return uint64(st.Dev), int64(fs.Bavail) * int64(fs.Bsize), true
}
