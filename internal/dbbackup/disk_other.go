//go:build !linux

package dbbackup

func diskOf(string) (uint64, int64, bool) { return 0, 0, false }
