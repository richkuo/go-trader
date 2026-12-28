package main

type stateDiskFile struct {
	Device uint64
	Inode  uint64
	Size   uint64
}

type stateDiskSpace struct {
	Available   uint64
	TotalBlocks uint64
}
