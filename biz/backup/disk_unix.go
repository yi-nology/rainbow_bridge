//go:build !windows

package backup

import (
	"math"
	"syscall"
)

func diskFree(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return saturatingFreeSpace(uint64(stat.Bavail), uint64(stat.Bsize)), nil
}

// saturatingFreeSpace multiplies two unsigned filesystem counters in uint64
// space and clamps the result to MaxInt64.
//
// Both factors are unsigned; converting them separately to int64 can
// overflow on large filesystems (a negative result would read as "no space
// left" and block every backup). Saturating keeps the value monotone:
// an overflowing filesystem reports "plenty of space" rather than a wrong
// negative number.
func saturatingFreeSpace(blocks, blockSize uint64) int64 {
	// Check for overflow BEFORE multiplying: the uint64 product itself wraps
	// (MaxUint64*MaxUint64 == 1), so a post-multiplication comparison would
	// already have lost the information it is supposed to catch.
	if blockSize != 0 && blocks > uint64(math.MaxInt64)/blockSize {
		return math.MaxInt64
	}
	free := blocks * blockSize
	if free > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(free)
}
