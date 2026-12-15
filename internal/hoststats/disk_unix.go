//go:build linux || darwin

package hoststats

import "syscall"

func disk(path string) (used, total uint64) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0
	}
	bs := uint64(fs.Bsize)
	total = uint64(fs.Blocks) * bs
	used = total - uint64(fs.Bfree)*bs
	return used, total
}
