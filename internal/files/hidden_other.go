//go:build !windows

package files

import "io/fs"

// Names with a dot are settings that hardly anybody wants to copy.
func hidden(d fs.DirEntry) bool { return len(d.Name()) > 0 && d.Name()[0] == '.' }
