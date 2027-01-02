package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The server's own machine: how busy it is, what is in it and what needs attention.

// HostSample is one point in the graphs of the server.
type HostSample struct {
	T     int64   `json:"t"`
	CPU   float64 `json:"cpu"`
	Mem   uint64  `json:"mem"`
	Swap  uint64  `json:"swap"`
	Rx    float64 `json:"rx"` // all adapters together
	Tx    float64 `json:"tx"`
	Read  float64 `json:"read"` // the drive that the server runs from
	Write float64 `json:"write"`
}

// SystemDrive is the drive that the server runs from.
type SystemDrive struct {
	Name    string  `json:"name"`
	Model   string  `json:"model"`
	Size    uint64  `json:"size"`
	Kind    string  `json:"kind"` // usb, sata, nvme and so on
	Disc    bool    `json:"disc"` // a CD or DVD
	ReadPS  float64 `json:"readPs"`
	WritePS float64 `json:"writePs"`
}

// ServiceState is a network service of the server.
type ServiceState struct {
	Name  string `json:"name"`
	State string `json:"state"` // active, inactive, failed, activating
}

// Notice is something on the server that the administrator should know.
type Notice struct {
	Level string `json:"level"` // warn or bad
	Text  string `json:"text"`
	Link  string `json:"link,omitempty"` // where to do something about it, such as #server/storage
}

const (
	NoticeWarn = "warn"
	NoticeBad  = "bad"
)

// notices collects what the Summary shows at the top. s.view already covers a
// problem with the network services and a server that can't save.
func (s *Server) notices(st *State) []Notice {
	out := []Notice{}
	for _, r := range st.failedBackups() {
		out = append(out, Notice{NoticeBad, "The last run of the schedule \"" + r.Name + "\" failed.", "#server/schedules"})
	}
	n := 0
	for _, f := range st.Findings {
		if f.State == proto.FoundOpen {
			n++
		}
	}
	if n > 0 {
		out = append(out, Notice{NoticeBad, fmt.Sprintf("Virus scans found %d infected files that are still there.", n), "#server/virus"})
	}
	return append(append(out, s.bootNotices(st)...), s.healthNotices(st)...)
}

// services lists the units whose state the Summary shows.
var services = []struct{ name, unit string }{
	{"DHCP (Kea)", "kea-dhcp4-server"}, {"DNS (BIND)", "named"}, {"TFTP", "tftpd-hpa"}, {"NFS", "nfs-server"},
}

type hostMonitor struct {
	sys   *System
	look  chan struct{} // the hardware changed
	stats *agent.Stats

	mu       sync.Mutex
	last     proto.HostStatus
	history  []HostSample
	drive    *SystemDrive
	services []ServiceState
	inv      *proto.Inventory
	drives   []byte                 // what lsblk said at the same time
	found    func(*proto.Inventory) // called after each look
	invAt    time.Time
}

func newHostMonitor(sys *System) *hostMonitor {
	return &hostMonitor{sys: sys, look: make(chan struct{}, 1), stats: agent.NewStats()}
}

// status is the latest measurement, in the form that clients send too.
func (m *hostMonitor) status() proto.HostStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last
}

func (m *hostMonitor) run(ctx context.Context) {
	go func() {
		for ctx.Err() == nil {
			if err := agent.WatchDevices(ctx, m.look); err != nil && ctx.Err() == nil {
				log.Print("watching for new hardware: ", err)
				return
			}
		}
	}()
	go func() {
		for {
			m.inventory()
			select {
			case <-ctx.Done():
				return
			case <-m.look:
				time.Sleep(2 * time.Second) // one device causes several events
				select {
				case <-m.look:
				default:
				}
			}
		}
	}()
	go func() {
		m.checkServices()
		for t := time.NewTicker(15 * time.Second); ; {
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
				m.checkServices()
			}
		}
	}()
	t := time.NewTicker(historyStep)
	defer t.Stop()
	for {
		m.sample()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *hostMonitor) sample() {
	m.mu.Lock()
	name := ""
	if m.drive != nil {
		name = m.drive.Name
	}
	m.mu.Unlock()
	h := m.stats.Host()
	read, write := m.stats.Disk(name)
	x := HostSample{T: time.Now().UnixMilli(), CPU: h.CPUPercent, Mem: h.MemUsed, Swap: h.SwapUsed, Read: read, Write: write}
	for _, n := range h.NICs {
		x.Rx += n.RxPS
		x.Tx += n.TxPS
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = h
	if m.drive != nil && m.drive.Name == name {
		m.drive.ReadPS, m.drive.WritePS = read, write
	}
	m.history = append(m.history, x)
	if len(m.history) > historyLen {
		m.history = append([]HostSample{}, m.history[len(m.history)-historyLen:]...)
	}
}

func (m *hostMonitor) inventory() {
	inv := agent.CollectInventory("")
	inv.WindowsKey = "" // no use here, and nobody asked for it
	d := systemDrive()
	b, err := listBlocks()
	if err != nil {
		log.Print("lsblk: ", err)
	}
	m.mu.Lock()
	m.inv, m.invAt, m.drive, m.drives = &inv, time.Now(), d, b
	m.mu.Unlock()
	if m.found != nil {
		m.found(&inv)
	}
}

func (m *hostMonitor) checkServices() {
	if m.sys.Dev {
		return
	}
	args := []string{"is-active"}
	for _, x := range services {
		args = append(args, x.unit)
	}
	out, _ := exec.Command("systemctl", args...).Output() // fails when one of them is off
	l := serviceStates(string(out))
	for i, k := range []string{svcDHCP, svcDNS, svcTFTP} {
		if i < len(l) && m.sys.moves.address(k) != "" { // that it works is tested all the time
			l[i].Name, l[i].State = l[i].Name+", in its container", "active"
		}
	}
	m.mu.Lock()
	m.services = l
	m.mu.Unlock()
}

func serviceStates(out string) []ServiceState {
	l := []ServiceState{}
	lines := strings.Fields(out)
	for i, x := range services {
		if i < len(lines) {
			l = append(l, ServiceState{Name: x.name, State: lines[i]})
		}
	}
	return l
}

// liveMedium is where the system's own files are, on the USB drive, disc or
// local drive that the server started from.
const liveMedium = "/run/live/medium"

func systemDrive() *SystemDrive {
	src, err := exec.Command("findmnt", "-n", "-o", "SOURCE", liveMedium).Output()
	if err != nil {
		return nil
	}
	// -s lists the drive that a partition is on.
	out, err := exec.Command("lsblk", "-J", "-b", "-s", "-o", "NAME,TYPE,SIZE,MODEL,TRAN", strings.TrimSpace(string(src))).Output()
	if err != nil {
		return nil
	}
	return parseSystemDrive(out)
}

func parseSystemDrive(b []byte) *SystemDrive {
	var in struct {
		Blockdevices []lsblkDev `json:"blockdevices"`
	}
	if json.Unmarshal(b, &in) != nil || len(in.Blockdevices) == 0 {
		return nil
	}
	d := in.Blockdevices[0]
	for len(d.Children) > 0 {
		d = d.Children[0]
	}
	return &SystemDrive{Name: d.Name, Model: strings.TrimSpace(d.Model), Size: d.Size, Kind: d.Tran, Disc: d.Type == "rom"}
}

// fill adds what the monitor knows to the view of the server.
func (m *hostMonitor) fill(h *hostView) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h.Status, h.Services, h.Inventory, h.InventoryAt = m.last, m.services, m.inv, m.invAt
	if m.drive != nil {
		d := *m.drive
		h.Drive = &d
	}
}

func (s *Server) hostRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/server/history", func(w http.ResponseWriter, r *http.Request) {
		s.host.mu.Lock()
		l := append([]HostSample{}, s.host.history...)
		s.host.mu.Unlock()
		writeJSON(w, l)
	})
	mux.HandleFunc("POST /api/server/refresh", func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.Dev {
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			agent.Rescan(ctx)
		}
		s.host.inventory()
		s.events.add(r.Context(), 0, "Refresh the server's hardware", nil)
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/server/record", func(w http.ResponseWriter, r *http.Request) {
		if s.store.Get().GLPI == nil {
			httpError(w, http.StatusConflict, errNoGLPI)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		rec := &proto.Record{Hardware: agent.LocalHardware(ctx), Volumes: []proto.WinVolume{}, Windows: []proto.Windows{}, Notes: []string{}}
		var err error
		if ctx.Err() != nil {
			err = errors.New("reading the hardware took too long")
		}
		s.events.add(ctx, 0, "Read the server's hardware for GLPI", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.answerRecord(w, r, machineKey{client: serverRecord}, rec, nil, "")
	})
	mux.HandleFunc("POST /api/server/glpi", func(w http.ResponseWriter, r *http.Request) { s.sendRecord(w, r, machineKey{client: serverRecord}) })
}

// serverRecord stands for the server itself where a record belongs to a client.
const serverRecord = 0
