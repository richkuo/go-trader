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
		return stateDiskFile{Device: uint64(st.Dev), Inode: st.Ino, Size: uint64(st.Size)}, nil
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
		return stateDiskSpace{Available: st.Bavail * uint64(st.Bsize), TotalBlocks: st.Blocks}, nil
	}
}
