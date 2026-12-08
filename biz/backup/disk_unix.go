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
	// Bsize is int64 on Linux but uint32 on Darwin; Bavail is uint64 on both.
	// Normalise the block size through int64 first: on Linux a negative block
	// size would otherwise wrap to a huge uint64 and make the free-space
	// figure wrong (and the sign check would be meaningless on Darwin).
	return saturatingFreeSpace(uint64(stat.Bavail), normalizeBlockSize(int64(stat.Bsize))), nil
}

// normalizeBlockSize clamps a possibly negative block size to zero.
//
// syscall.Statfs_t.Bsize is int64 on Linux (uint32 on Darwin); a negative
// value must never reach the uint64 conversion, where it would wrap to a
// huge number and make the free-space figure wrong.
func normalizeBlockSize(blockSize int64) int64 {
	if blockSize < 0 {
		return 0
	}
	return blockSize
}

// saturatingFreeSpace multiplies the available block count by the block
// size and clamps the result to MaxInt64.
//
// The block size arrives as a non-negative int64 (see normalizeBlockSize);
// the multiplication is done in uint64 space. Both factors are unsigned, so
// converting them separately to int64 can overflow on large filesystems (a
// negative result would read as "no space left" and block every backup).
// Saturating keeps the value monotone: an overflowing filesystem reports
// "plenty of space" rather than a wrong negative number.
func saturatingFreeSpace(blocks uint64, blockSize int64) int64 {
	if blockSize <= 0 {
		return 0
	}
	// Check for overflow BEFORE multiplying: the uint64 product itself wraps
	// (MaxUint64*MaxUint64 == 1), so a post-multiplication comparison would
	// already have lost the information it is supposed to catch.
	if blocks > math.MaxInt64/uint64(blockSize) {
		return math.MaxInt64
	}
	free := blocks * uint64(blockSize)
	if free > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(free)
}
