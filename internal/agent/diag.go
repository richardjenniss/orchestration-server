package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"os"

	"github.com/richardjenniss/orchestration-server/internal/diag"
)

// diagnose reads the state of this client, with what QEMU printed about its VMs.
func (a *Agent) diagnose(ctx context.Context) (json.RawMessage, error) {
	l, err := diag.Linux(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range a.vms.all() {
		if b := lastPart(v.file("vm.log"), 16<<10); b != "" {
			l = append(l, diag.Section{Name: "Log of QEMU, VM " + cmp.Or(v.vmID, "main"), Text: b, Keep: diag.KeepLast, Lines: 10})
		}
	}
	return json.Marshal(l)
}

// lastPart reads the end of a file.
func lastPart(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		f.Seek(-n, 2)
	}
	b := make([]byte, n)
	k, _ := f.Read(b)
	return string(b[:k])
}
