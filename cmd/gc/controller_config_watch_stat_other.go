//go:build !unix

package main

import "os"

// statConfigWatchAttrStamp reads path's attribute stamp, following symlinks,
// and reports false when it cannot be read. Off Unix there is no inode-change
// time or ownership to read, so the stamp is mtime, size and mode: a bare
// Chmod event that moved none of them is ignored.
func statConfigWatchAttrStamp(path string) (configWatchAttrStamp, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return configWatchAttrStamp{}, false
	}
	return configWatchAttrStamp{
		mtime: info.ModTime().UnixNano(),
		size:  info.Size(),
		mode:  uint32(info.Mode()),
	}, true
}
