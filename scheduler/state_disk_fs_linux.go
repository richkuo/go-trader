package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

func readStateDiskFile(path string) (stateDiskFile, error) {
	var st unix.Stat_t
	for {
		err := unix.Stat(path, &st)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return stateDiskFile{}, err
		}
		return stateDiskFile{Device: uint64(st.Dev), Inode: uint64(st.Ino), Size: uint64(st.Size)}, nil
	}
}

func readStateDiskSpace(path string) (stateDiskSpace, error) {
	var st unix.Statfs_t
	for {
		err := unix.Statfs(path, &st)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return stateDiskSpace{}, err
		}
		unit := uint64(st.Frsize)
		if unit == 0 {
			unit = uint64(st.Bsize)
		}
		return stateDiskSpace{Available: uint64(st.Bavail) * unit, TotalBlocks: uint64(st.Blocks)}, nil
	}
}
