package glpi

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Match is an entry that GLPI already has.
type Match struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	By   string `json:"by"` // what it was recognized by
	URL  string `json:"url"`
}

// Computer is what gets sent for one machine.
type Computer struct {
	Name     string
	Hardware proto.Hardware
	Volumes  []proto.WinVolume
	Windows  *proto.Windows // or Linux. nil without a readable installation
	Key      string         // the product key to record
	// DrivesRead is false when Windows and the volumes are unknown, not absent.
	DrivesRead bool
	// For a VM or container: itself, and the computer that it is on.
	Guest *Guest
	Host  *proto.Hardware
	// Guests are the VMs and containers on this computer.
	Guests []Guest
}

// FindComputer looks for a machine in every entity that the account can see.
func (c *Client) FindComputer(ctx context.Context, h *proto.Hardware) (m *Match, err error) {
	err = c.everywhere(ctx, func() error {
		m, err = c.find(ctx, h)
		return err
	})
	return m, err
}

// find is FindComputer in the entities that are in view now.
func (c *Client) find(ctx context.Context, h *proto.Hardware) (*Match, error) {
	m, err := c.findBy(ctx, "serial", h.Serial)
	if m == nil && err == nil {
		m, err = c.findBy(ctx, "uuid", h.UUID)
	}
	return m, err
}

func (c *Client) findBy(ctx context.Context, field, value string) (*Match, error) {
	if value == "" {
		return nil, nil
	}
	l, err := c.findAll(ctx, "Computer", field, value)
	for _, r := range l {
		if r.Int("is_deleted") == 0 && r.Int("is_template") == 0 {
			by := map[string]string{"serial": "serial number", "uuid": "UUID"}[field]
			return &Match{ID: r.Int("id"), Name: r.Str("name"), By: by, URL: c.link("computer", r.Int("id"))}, err
		}
	}
	return nil, err
}

// part is a component of a computer.
type part struct {
	label  string
	kind   string // the end of GLPI's type names: DeviceMemory, Item_DeviceMemory
	name   string
	device F // fields for a new kind of component
	item   F // fields of this one piece
}

func (p part) column() string {
	if p.kind == "Memory" {
		return "devicememories_id"
	}
	return "device" + strings.ToLower(p.kind) + "s_id"
}

// partKinds are the components that this package takes care of.
var partKinds = []string{"Processor", "Memory", "HardDrive", "Motherboard", "Firmware", "GraphicCard", "SoundCard", "NetworkCard", "Control"}

// sender carries the state of one transfer.
type sender struct {
	*Client
	*Report
	ctx   context.Context
	err   error // a lost connection, which ends everything
	prune bool
	left  []string // what is in GLPI but not on the machine
}

// try notes a problem and reports whether it went well.
func (s *sender) try(what string, err error) bool {
	if e := s.attempt(what, err); e != nil {
		s.err = e
	}
	return err == nil
}

// drop is dropdown for a field that may stay empty if the account can't add to the list.
func (s *sender) drop(itemtype, name string, extra F) int {
	if s.err != nil {
		return 0
	}
	id, err := s.dropdown(s.ctx, itemtype, name, extra)
	s.try(fmt.Sprintf("%s %q", itemtype, name), err)
	return id
}

func (s *sender) maker(name string) int { return s.drop("Manufacturer", name, nil) }

// stale handles entries that the machine doesn't have any more.
func (s *sender) stale(what, itemtype string, ids []int) {
	if len(ids) == 0 {
		return
	}
	if !s.prune {
		if len(ids) == 1 {
			what = strings.TrimSuffix(what, "s")
		}
		s.left = append(s.left, fmt.Sprintf("%d %s", len(ids), what))
		return
	}
	for _, id := range ids {
		if s.err == nil {
			s.try("Remove "+what, s.remove(s.ctx, itemtype, id))
		}
	}
}

// SendComputer adds a machine, or updates the entry with the id old. prune
// also removes parts, volumes and software that the machine no longer has. It
// returns the address of the entry even when the connection broke on the way.
func (c *Client) SendComputer(ctx context.Context, m *Computer, old int, prune bool, rep *Report) (string, error) {
	s := &sender{Client: c, Report: rep, ctx: ctx, prune: prune}
	h := &m.Hardware
	s.step(1, "Adding the computer")
	kind := h.Chassis
	switch kind {
	case "Portable", "Laptop", "Notebook", "Sub Notebook", "Convertible", "Detachable":
		kind = "Laptop"
	}
	if old != 0 {
		var r Row
		if err := c.call(ctx, "GET", fmt.Sprintf("Computer/%d", old), nil, &r, nil); err != nil {
			return "", err
		}
		if e := r.Int("entities_id"); e != c.entity { // new parts belong where the computer is
			was := c.entity
			c.entity = e
			c.cache = map[string]int{}
			defer func() { c.entity, c.cache = was, map[string]int{}; c.activate(context.WithoutCancel(ctx), was) }()
			if err := c.activate(ctx, e); err != nil {
				return "", err
			}
		}
	}
	f := F{"name": m.Name, "serial": h.Serial, "uuid": h.UUID, "otherserial": h.AssetTag, "manufacturers_id": s.maker(h.Manufacturer),
		"computermodels_id": s.drop("ComputerModel", h.Model, nil), "computertypes_id": s.drop("ComputerType", kind, nil)}
	if s.err != nil {
		return "", s.err
	}
	id := old
	if old != 0 {
		for k, v := range f { // an unknown detail must not erase a known one
			if v == "" || v == 0 {
				delete(f, k)
			}
		}
		if err := c.update(ctx, "Computer", old, f); err != nil {
			return "", err
		}
	} else {
		f["entities_id"] = c.entity
		f["comment"] = "Added by the orchestration server on " + time.Now().Format(time.DateOnly)
		var err error
		if id, err = c.add(ctx, "Computer", f); err != nil {
			return "", err
		}
	}
	link := F{"items_id": id, "itemtype": "Computer", "entities_id": c.entity}

	s.step(5, "Adding the hardware")
	s.parts(id, link, s.partsOf(h), old != 0)
	s.step(25, "Adding the network ports")
	s.ports(id, link, h.Ports, old != 0, h.Virtual)
	if m.DrivesRead {
		s.volumes(id, link, m, old != 0)
	}
	if m.Windows != nil {
		s.step(35, "Adding %s", m.system())
		s.windows(id, link, m, old != 0)
		s.software(id, link, m.Windows.Software, old != 0)
	}
	s.guests(id, m)
	if len(s.left) > 0 {
		rep.Problems = append(rep.Problems, "In GLPI but not found on the computer, left alone: "+strings.Join(s.left, ", "))
	}
	return c.link("computer", id), s.err
}

func with(link F, more F) F {
	f := F{}
	for _, m := range []F{link, more} {
		for k, v := range m {
			f[k] = v
		}
	}
	return f
}

func (s *sender) partsOf(h *proto.Hardware) (out []part) {
	for _, p := range h.CPUs {
		device := F{"manufacturers_id": s.maker(p.Vendor), "frequence": p.MHz, "frequency_default": p.MHz, "nbcores_default": p.Cores, "nbthreads_default": p.Threads}
		if h.Virtual { // the model is that of the client, but not the number of cores
			delete(device, "nbcores_default")
			delete(device, "nbthreads_default")
		}
		out = append(out, part{"Processor", "Processor", cmp.Or(p.Name, "Unknown processor"), device,
			F{"frequency": cmp.Or(p.CurMHz, p.MHz), "nbcores": p.Cores, "nbthreads": p.Threads}})
	}
	for _, p := range h.Memory {
		speed := ""
		if p.MTs > 0 {
			speed = fmt.Sprintf("%d MT/s", p.MTs)
		}
		name := strings.Join(strings.Fields(strings.Join([]string{p.Part, p.Type, p.Form, speed}, " ")), " ")
		out = append(out, part{"Memory", "Memory", cmp.Or(name, "Memory"),
			F{"manufacturers_id": s.maker(p.Vendor), "frequence": p.MTs, "size_default": p.MiB, "devicememorytypes_id": s.drop("DeviceMemoryType", p.Type, nil)},
			F{"size": p.MiB, "serial": p.Serial, "busID": p.Slot}})
	}
	for _, p := range h.Disks {
		item := F{"capacity": p.MiB, "serial": p.Serial}
		if p.Slot != "" { // tells the disks of a VM apart, which have no serial numbers
			item["busID"] = p.Slot
		}
		out = append(out, part{"Drive " + p.Name, "HardDrive", p.Model,
			F{"capacity_default": p.MiB, "comment": p.Kind, "interfacetypes_id": s.drop("InterfaceType", p.Bus, nil)},
			item})
	}
	if b := h.Board; b.Model != "" {
		out = append(out, part{"Mainboard", "Motherboard", b.Model, F{"manufacturers_id": s.maker(b.Vendor)}, F{"serial": b.Serial}})
	}
	if b := h.BIOS; b.Version != "" {
		f := F{"manufacturers_id": s.maker(b.Vendor), "version": b.Version}
		if b.Date != "" {
			f["date"] = b.Date
		}
		out = append(out, part{"Firmware", "Firmware", strings.TrimSpace(b.Vendor + " BIOS " + b.Version), f, F{}})
	}
	for _, g := range []struct {
		kind string
		l    []proto.HWCard
	}{{"GraphicCard", h.GPUs}, {"SoundCard", h.Sound}, {"NetworkCard", h.NetCards}, {"Control", h.Controllers}} {
		for _, p := range g.l {
			f := F{"busID": p.Slot}
			if p.MAC != "" {
				f["mac"] = p.MAC
			}
			out = append(out, part{cmp.Or(p.Class, g.kind), g.kind, cmp.Or(p.Name, "Unknown device"), F{"manufacturers_id": s.maker(p.Vendor)}, f})
		}
	}
	return out
}

func (s *sender) parts(id int, link F, parts []part, update bool) {
	have := map[string][]Row{}
	if update {
		for _, k := range partKinds {
			if s.err != nil {
				return
			}
			l, err := s.children(s.ctx, "Computer", id, "Item_Device"+k)
			if !s.try("Parts in GLPI", err) {
				return // without this list everything would be added twice
			}
			have[k] = l
		}
	}
	// take removes the entry for a piece from the list and returns it.
	take := func(p part, device int) Row {
		best, score := -1, 0
		serial, _ := p.item["serial"].(string)
		for i, r := range have[p.kind] {
			n := 0
			switch {
			case serial != "" && same(r.Str("serial"), serial):
				n = 4 // the same piece, even if GLPI has it under another name
			case r.Int(p.column()) != device || serial != "" && r.Str("serial") != "":
				continue
			case p.item["busID"] != nil && r.Str("busID") == p.item["busID"]:
				n = 3
			default:
				n = 1
			}
			if n > score {
				best, score = i, n
			}
		}
		if best < 0 {
			return nil
		}
		r := have[p.kind][best]
		have[p.kind] = slices.Delete(have[p.kind], best, best+1)
		return r
	}
	for i, p := range parts {
		if s.err != nil {
			return
		}
		s.step(5+20*float64(i)/float64(len(parts)), "Adding the hardware")
		dev, err := s.device(s.ctx, "Device"+p.kind, p.name, p.device)
		if !s.try(p.label, err) {
			continue
		}
		if r := take(p, dev); r != nil {
			ch := F{}
			for k, v := range p.item {
				if x := fmt.Sprint(v); x != "" && x != "0" && r.Str(k) != x {
					ch[k] = v
				}
			}
			if len(ch) > 0 {
				s.try(p.label, s.update(s.ctx, "Item_Device"+p.kind, r.Int("id"), ch))
			}
			continue
		}
		_, err = s.add(s.ctx, "Item_Device"+p.kind, with(with(link, F{p.column(): dev}), p.item))
		s.try(p.label, err)
	}
	if update {
		var n int
		for _, k := range partKinds {
			if !s.prune {
				n += len(have[k])
				continue
			}
			s.stale("parts", "Item_Device"+k, rowIDs(have[k]))
		}
		if n > 0 {
			s.left = append(s.left, fmt.Sprintf("%d parts", n))
		}
	}
}

func rowIDs(l []Row) (ids []int) {
	for _, r := range l {
		ids = append(ids, r.Int("id"))
	}
	return ids
}

func addresses(ips []string) F {
	m := F{}
	for i, ip := range ips {
		m[fmt.Sprint(-i-1)] = ip // negative keys are new entries
	}
	return m
}

func (s *sender) ports(id int, link F, ports []proto.HWPort, update, virtual bool) {
	if s.err != nil {
		return
	}
	var have []Row
	if update {
		var err error
		if have, err = s.children(s.ctx, "Computer", id, "NetworkPort"); !s.try("Network ports in GLPI", err) {
			return
		}
	}
	for n, p := range ports {
		// The address identifies a port. The name may differ, for example when
		// Windows reported it. GLPI's own entry stays as it is then.
		if s.err != nil {
			return
		}
		if i := slices.IndexFunc(have, func(r Row) bool { return same(r.Str("mac"), p.MAC) }); i >= 0 {
			if virtual { // it may have been off the first time, and had no address
				s.portAddresses(have[i].Int("id"), p)
			}
			continue
		}
		f := F{"name": p.Name, "mac": p.MAC, "logical_number": n + 1, "instantiation_type": "NetworkPortEthernet"}
		if p.WiFi {
			f["instantiation_type"] = "NetworkPortWifi"
		}
		if len(p.IPs) > 0 {
			f["_create_children"], f["NetworkName_name"], f["NetworkName__ipaddresses"] = 1, "", addresses(p.IPs)
		}
		_, err := s.add(s.ctx, "NetworkPort", with(link, f))
		s.try("Network port "+p.Name, err)
	}
}

// portAddresses gives a port in GLPI the addresses that it lacks.
func (s *sender) portAddresses(port int, p proto.HWPort) {
	if len(p.IPs) == 0 {
		return
	}
	names, err := s.children(s.ctx, "NetworkPort", port, "NetworkName")
	if !s.try("Addresses in GLPI", err) {
		return
	}
	if len(names) == 0 {
		_, err := s.add(s.ctx, "NetworkName", F{"itemtype": "NetworkPort", "items_id": port, "entities_id": s.entity, "name": "", "_ipaddresses": addresses(p.IPs)})
		s.try("Addresses of "+p.Name, err)
		return
	}
	have, err := s.children(s.ctx, "NetworkName", names[0].Int("id"), "IPAddress")
	if !s.try("Addresses in GLPI", err) {
		return
	}
	for _, ip := range p.IPs {
		if s.err == nil && !slices.ContainsFunc(have, func(r Row) bool { return same(r.Str("name"), ip) }) {
			_, err := s.add(s.ctx, "IPAddress", F{"itemtype": "NetworkName", "items_id": names[0].Int("id"), "entities_id": s.entity, "name": ip})
			s.try("Address "+ip, err)
		}
	}
}

func (s *sender) volumes(id int, link F, m *Computer, update bool) {
	if s.err != nil {
		return
	}
	var have []Row
	if update {
		var err error
		if have, err = s.children(s.ctx, "Computer", id, "Item_Disk"); !s.try("Volumes in GLPI", err) {
			return
		}
	}
	for _, v := range m.Volumes {
		if s.err != nil {
			return
		}
		if v.FSType != "ntfs" && v.FSType != "BitLocker" && v.FSType != "ReFS" {
			continue
		}
		fs := "NTFS"
		if v.FSType == "ReFS" {
			fs = "ReFS"
		}
		f := F{"name": cmp.Or(v.Label, v.Role), "device": v.Path, "totalsize": v.MiB, "freesize": v.FreeMiB, "filesystems_id": s.drop("Filesystem", fs, nil)}
		if m.Windows != nil && m.Windows.Volume == v.Path {
			f["mountpoint"] = "C:"
		}
		if v.FSType == "BitLocker" {
			f["encryption_status"], f["encryption_tool"] = 1, "BitLocker"
		}
		if v.Locked {
			delete(f, "freesize") // unknown, not full
		}
		i := slices.IndexFunc(have, func(r Row) bool {
			return r.Str("device") == v.Path || f["mountpoint"] != nil && same(r.Str("mountpoint"), "C:")
		})
		if i >= 0 {
			s.try("Volume "+v.Path, s.update(s.ctx, "Item_Disk", have[i].Int("id"), f))
			have = slices.Delete(have, i, i+1)
			continue
		}
		_, err := s.add(s.ctx, "Item_Disk", with(link, f))
		s.try("Volume "+v.Path, err)
	}
	s.stale("volumes", "Item_Disk", rowIDs(have))
}

func (m *Computer) system() string {
	if m.Windows.Linux {
		return "Linux"
	}
	return "Windows"
}

func (s *sender) windows(id int, link F, m *Computer, update bool) {
	if s.err != nil {
		return
	}
	w := m.Windows
	kernel := "MSWin32"
	if w.Linux {
		kernel = "Linux"
	}
	f := F{
		"operatingsystems_id":              s.drop("OperatingSystem", w.Product, nil),
		"operatingsystemversions_id":       s.drop("OperatingSystemVersion", w.Release, nil),
		"operatingsystemarchitectures_id":  s.drop("OperatingSystemArchitecture", w.Arch, nil),
		"operatingsystemeditions_id":       s.drop("OperatingSystemEdition", w.Edition, nil),
		"operatingsystemkernelversions_id": s.drop("OperatingSystemKernelVersion", w.Build, F{"operatingsystemkernels_id": s.drop("OperatingSystemKernel", kernel, nil)}),
		"licenseid":                        w.ProductID, "owner": w.Owner, "company": w.Company,
	}
	if m.Key != "" {
		f["license_number"] = m.Key
	}
	if w.Installed != "" {
		f["install_date"] = w.Installed
	}
	if s.err != nil {
		return
	}
	if update {
		l, err := s.children(s.ctx, "Computer", id, "Item_OperatingSystem")
		if !s.try(m.system(), err) {
			return
		}
		if len(l) > 0 {
			s.try(m.system(), s.update(s.ctx, "Item_OperatingSystem", l[0].Int("id"), f))
			return
		}
	}
	_, err := s.add(s.ctx, "Item_OperatingSystem", with(link, f))
	what := m.system()
	if m.Key != "" {
		what += " and product key"
	}
	s.try(what, err)
}

func (s *sender) software(id int, link F, apps []proto.Software, update bool) {
	type title struct {
		name  string // lower case
		maker int
	}
	type version struct {
		title int
		name  string
	}
	of := func(a proto.Software) title { return title{strings.ToLower(cut(a.Name)), s.maker(a.Publisher)} }
	installed := map[int]int{} // version -> entry on this computer
	if update && s.err == nil {
		l, err := s.children(s.ctx, "Computer", id, "Item_SoftwareVersion")
		if !s.try("Software in GLPI", err) {
			return
		}
		for _, r := range l {
			installed[r.Int("softwareversions_id")] = r.Int("id")
		}
	}

	// The titles
	ids, fresh, done := map[title]int{}, map[int]bool{}, map[title]bool{}
	var missing []title
	var rows []F
	for i, a := range apps {
		k := of(a)
		if s.err != nil {
			return
		}
		if done[k] {
			continue
		}
		done[k] = true
		s.step(38+40*float64(i)/float64(len(apps)), "Matching software, %d of %d", i+1, len(apps))
		hits, err := s.findAll(s.ctx, "Software", "name", cut(a.Name))
		if !s.try("Software "+a.Name, err) {
			continue
		}
		at := slices.IndexFunc(hits, func(r Row) bool { return r.Int("manufacturers_id") == k.maker })
		if at < 0 {
			at = slices.IndexFunc(hits, func(r Row) bool { return r.Int("manufacturers_id") == 0 })
		}
		if at >= 0 {
			ids[k] = hits[at].Int("id")
			continue
		}
		missing = append(missing, k)
		rows = append(rows, F{"name": cut(a.Name), "manufacturers_id": k.maker, "entities_id": s.entity, "is_recursive": 1})
	}
	bulk := func(itemtype string, rows []F, from float64, what string) []int {
		if s.err != nil || len(rows) == 0 {
			return make([]int, len(rows))
		}
		got, problems, err := s.addMany(s.ctx, itemtype, rows, func(n int) {
			s.step(from+7*float64(n)/float64(len(rows)), "Adding software")
		})
		for _, p := range problems {
			s.Problems = appendNew(s.Problems, what+": "+p)
		}
		s.err = err
		return append(got, make([]int, len(rows)-len(got))...)
	}
	for i, n := range bulk("Software", rows, 78, "Software") {
		if n != 0 {
			ids[missing[i]], fresh[n] = n, true
		}
	}

	// Their versions
	versions, known := map[version]int{}, map[int]bool{}
	var want []version
	dates := map[version]string{}
	rows = nil
	var add []version
	for _, a := range apps {
		t := ids[of(a)]
		if t == 0 || s.err != nil {
			continue
		}
		if !known[t] && !fresh[t] {
			l, err := s.children(s.ctx, "Software", t, "SoftwareVersion")
			if !s.try("Versions of "+a.Name, err) {
				continue
			}
			for _, r := range l {
				versions[version{t, strings.ToLower(r.Str("name"))}] = r.Int("id")
			}
		}
		known[t] = true
		name := cmp.Or(cut(a.Version), "N/A")
		v := version{t, strings.ToLower(name)}
		if _, seen := dates[v]; !seen {
			want = append(want, v)
			if versions[v] == 0 {
				add = append(add, v)
				rows = append(rows, F{"softwares_id": t, "name": name, "entities_id": s.entity, "is_recursive": 1})
			}
		}
		dates[v] = cmp.Or(a.Date, dates[v])
	}
	for i, n := range bulk("SoftwareVersion", rows, 85, "Software version") {
		versions[add[i]] = n
	}

	// The installations
	rows = nil
	for _, v := range want {
		n := versions[v]
		if n == 0 {
			continue
		}
		if _, ok := installed[n]; ok {
			delete(installed, n)
			continue
		}
		f := F{"softwareversions_id": n}
		if dates[v] != "" {
			f["date_install"] = dates[v]
		}
		rows = append(rows, with(link, f))
	}
	bulk("Item_SoftwareVersion", rows, 92, "Installed software")
	if s.err == nil {
		var old []int
		for _, n := range installed {
			old = append(old, n)
		}
		slices.Sort(old)
		s.stale("software versions", "Item_SoftwareVersion", old)
	}
}

// TryOut adds a computer and removes it again, to see that the account can do
// what a transfer needs.
func (c *Client) TryOut(ctx context.Context) error {
	id, err := c.add(ctx, "Computer", F{"name": "Test of the orchestration server", "entities_id": c.entity})
	if err != nil {
		return err
	}
	return c.call(ctx, "DELETE", fmt.Sprintf("Computer/%d?force_purge=true", id), nil, nil, nil)
}
