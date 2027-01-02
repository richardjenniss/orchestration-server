package winagent

import (
	"testing"
	"unsafe"
)

func TestDevMode(t *testing.T) {
	var d devMode
	if unsafe.Sizeof(d) != 220 || unsafe.Offsetof(d.width) != 172 || unsafe.Offsetof(d.fields) != 72 {
		t.Error(unsafe.Sizeof(d), unsafe.Offsetof(d.width), unsafe.Offsetof(d.fields))
	}
}
