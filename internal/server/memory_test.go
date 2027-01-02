package server

import (
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestVMMemory(t *testing.T) {
	for _, x := range []struct{ total, max, good, def int }{
		{60006, 58470, 55808, 29952}, // client 100, which gave its VM all but 1536 MB
		{16000, 14464, 13824, 7936},
		{8000, 6464, 6400, 4096},
	} {
		inv := &proto.Inventory{MemoryBytes: uint64(x.total) << 20}
		if m, g, d := maxVMMemory(inv), goodVMMemory(inv), newVMMemory(inv); m != x.max || g != x.good || d != x.def {
			t.Errorf("%d MB: at most %d, good %d, new VM %d", x.total, m, g, d)
		}
	}
}

func TestNotSaved(t *testing.T) {
	if x := notSavedText("it is a CD or DVD"); !strings.Contains(x, "(it is a CD or DVD)") {
		t.Error(x)
	}
	if x := notSavedText(""); strings.Contains(x, "(") {
		t.Error(x)
	}
}
