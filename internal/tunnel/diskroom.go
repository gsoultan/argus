package tunnel

// DiskReserve is what Argus leaves free on a disk it writes a copy to (a
// backup, a table's copy in Trash): the larger of 2 GiB and a tenth of the
// disk. Postgres stops for everyone when its disk fills, so a copy that
// would leave less than this is refused before it starts, and a backup that
// gets this close stops.
func DiskReserve(size int64) int64 {
	return max(2<<30, size/10)
}

// DiskRoom is how much may still be written to a disk with free bytes of
// size: free less the reserve, and never below zero.
func DiskRoom(free, size int64) int64 {
	return max(0, free-DiskReserve(size))
}
