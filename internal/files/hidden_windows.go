package files

import (
	"io/fs"
	"syscall"
)

func hidden(d fs.DirEntry) bool {
	i, err := d.Info()
	if err != nil {
		return true
	}
	a, ok := i.Sys().(*syscall.Win32FileAttributeData)
	return ok && a.FileAttributes&(syscall.FILE_ATTRIBUTE_HIDDEN|syscall.FILE_ATTRIBUTE_SYSTEM) != 0
}
