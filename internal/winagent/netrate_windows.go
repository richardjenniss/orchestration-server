package winagent

import (
	"net"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

var freeMibTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("FreeMibTable")

type netCount struct {
	rx, tx uint64
	at     time.Time
}

// nics measures the traffic of the real network adapters since the last call.
func (w *windowsPC) nics() []proto.NetRate {
	var t *windows.MibIfTable2
	if windows.GetIfTable2Ex(windows.MibIfTableNormal, &t) != nil {
		return nil
	}
	defer freeMibTable.Call(uintptr(unsafe.Pointer(t)))
	w.mu.Lock()
	defer w.mu.Unlock()
	now, next, out := time.Now(), map[uint64]netCount{}, []proto.NetRate{}
	rows := unsafe.Slice(&t.Table[0], t.NumEntries)
	for i := range rows {
		r := &rows[i]
		const hardware, filter = 1, 2
		if r.InterfaceAndOperStatusFlags&hardware == 0 || r.InterfaceAndOperStatusFlags&filter != 0 || r.PhysicalAddressLength != 6 {
			continue
		}
		n := proto.NetRate{Name: windows.UTF16ToString(r.Alias[:]), MAC: net.HardwareAddr(r.PhysicalAddress[:6]).String(), Up: r.OperStatus == windows.IfOperStatusUp}
		if s := r.ReceiveLinkSpeed; n.Up && s < 1<<50 { // all bits are set when it is unknown
			n.SpeedMb = int(s / 1e6)
		}
		c := netCount{r.InOctets, r.OutOctets, now}
		if old, ok := w.net[r.InterfaceLuid]; ok && c.rx >= old.rx && c.tx >= old.tx {
			if dt := now.Sub(old.at).Seconds(); dt > 0 {
				n.RxPS, n.TxPS = float64(int64(float64(c.rx-old.rx)/dt)), float64(int64(float64(c.tx-old.tx)/dt))
			}
		}
		next[r.InterfaceLuid] = c
		out = append(out, n)
	}
	w.net = next
	return out
}
