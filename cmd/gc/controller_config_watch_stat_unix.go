//go:build unix

package main

import "golang.org/x/sys/unix"

// statConfigWatchAttrStamp reads path's attribute stamp, following symlinks,
// and reports false when it cannot be read.
func statConfigWatchAttrStamp(path string) (configWatchAttrStamp, bool) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return configWatchAttrStamp{}, false
	}
	return configWatchAttrStamp{
		ctime: st.Ctim.Nano(),
		mtime: st.Mtim.Nano(),
		size:  st.Size,
		mode:  uint32(st.Mode), //nolint:unconvert // Darwin's field is uint16.
		uid:   st.Uid,
		gid:   st.Gid,
	}, true
}
