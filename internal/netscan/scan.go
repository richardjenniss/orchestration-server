package netscan

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// What a port is.
const (
	Ethernet     = "ethernet"
	FibreChannel = "fibrechannel"
	WiFi         = "wifi"
	Aggregate    = "lag"
	Virtual      = "virtual"
	Loopback     = "loopback"
)

// Device is everything that was read from a network device.
type Device struct {
	Address       string         `json:"address"`
	Name          string         `json:"name"`
	Descr         string         `json:"descr"`
	OID           string         `json:"oid"`
	Vendor        int            `json:"vendor"` // enterprise number
	Manufacturer  string         `json:"manufacturer"`
	Folder        string         `json:"folder"` // the manufacturer's folder in the device type library
	Model         string         `json:"model"`
	Serial        string         `json:"serial"`
	Software      string         `json:"software"`
	Contact       string         `json:"contact"`
	Location      string         `json:"location"`
	Bridge        bool           `json:"bridge"` // it knows VLANs, so it is probably a switch
	Units         []Unit         `json:"units"`  // more than one for a stack
	Modules       []string       `json:"modules"`
	Models        []string       `json:"models"` // as reported, empty when the device is vague
	Words         []string       `json:"words"`  // of the description that could be a model
	VLANs         map[int]string `json:"vlans"`
	VLANsComplete bool           `json:"vlansComplete"`
	Ports         []*Port        `json:"ports"`

	// Filled in by the lookup of the socket types.
	Reference []string `json:"reference"` // files of the library that were used
	Suggested []string `json:"suggested"` // models in the library with a similar name
	Notes     []string `json:"notes"`
}

type Unit struct {
	Model  string `json:"model"`
	Serial string `json:"serial"`
}

type Port struct {
	Index  int          `json:"index"`
	Role   string       `json:"role"`
	Name   string       `json:"name"`
	Descr  string       `json:"descr"`
	Alias  string       `json:"alias"`
	MTU    int          `json:"mtu"`
	Mbit   int          `json:"mbit"`
	Admin  int          `json:"admin"` // 1 is up
	Oper   int          `json:"oper"`
	MAC    string       `json:"mac"`
	Duplex int          `json:"duplex"`
	IPs    []string     `json:"ips"`
	VLANs  map[int]bool `json:"vlans"` // number and whether it is tagged
	LAG    int          `json:"lag"`   // index of the aggregate that it is part of
	Trunk  bool         `json:"trunk"`
	Media  string       `json:"media"`
	Socket string       `json:"socket"`
	Source string       `json:"source"` // where the socket type is known from
	Kind   string       `json:"kind"`   // its name in the library

	short string // another name to look for in the library
	Lane  int    `json:"lane"` // of a QSFP cage that is listed once per lane, from 1. 0 for others
}

// Physical reports whether the port has a socket.
func (p *Port) Physical() bool {
	return (p.Role == Ethernet || p.Role == FibreChannel) && p.Lane <= 1
}

func (d *Device) clone() *Device {
	x := *d
	x.Models, x.Words, x.Reference, x.Suggested, x.Notes = slices.Clone(d.Models), slices.Clone(d.Words), []string{}, nil, slices.Clone(d.Notes)
	x.Ports = make([]*Port, len(d.Ports))
	for i, p := range d.Ports {
		q := *p
		x.Ports[i] = &q
	}
	return &x
}

const (
	ent  = "1.3.6.1.4.1."
	mib2 = "1.3.6.1.2.1."
)

type maker struct{ name, folder string }

// vendors maps enterprise numbers to the name for GLPI and the folder in the library.
var vendors = map[int]maker{
	9: {"Cisco", "Cisco"}, 11: {"HPE", "HPE"}, 47196: {"HPE Aruba", "HPE"},
	14823: {"HPE Aruba", "HPE"}, 25506: {"H3C", "HPE"}, 43: {"3Com", "3Com"},
	2636: {"Juniper", "Juniper"}, 30065: {"Arista", "Arista"}, 4526: {"Netgear", "Netgear"},
	41112: {"Ubiquiti", "Ubiquiti"}, 10002: {"Ubiquiti", "Ubiquiti"},
	14988: {"MikroTik", "MikroTik"}, 674: {"Dell", "Dell"}, 6027: {"Dell", "Dell"},
	171: {"D-Link", "D-Link"}, 11863: {"TP-Link", "TP-Link"}, 890: {"Zyxel", "Zyxel"},
	1916: {"Extreme Networks", "Extreme Networks"}, 1991: {"Ruckus", "Ruckus"},
	1588: {"Brocade", "Brocade"}, 25053: {"Ruckus", "Ruckus"}, 2011: {"Huawei", "Huawei"},
	12356: {"Fortinet", "Fortinet"}, 25461: {"Palo Alto Networks", "Palo Alto Networks"},
	207: {"Allied Telesis", "Allied Telesis"}, 6486: {"Alcatel-Lucent", "Alcatel-Lucent"},
	259: {"Edgecore", "Edgecore"}, 4881: {"Ruijie", "Ruijie"}, 52642: {"FS", "FS"},
	3955: {"Linksys", "Linksys"}, 8741: {"SonicWall", "SonicWall"}, 8691: {"Moxa", "Moxa"},
	33049: {"Mellanox", "Mellanox"}, 45: {"Avaya", "Avaya"},
}

// Enterprise numbers with special treatment.
const (
	cisco    = 9
	hp       = 11
	aruba    = 47196
	juniper  = 2636
	netgear  = 4526
	mikrotik = 14988
	ubiquiti = 41112
	ubnt     = 10002
)

// Serial number objects for devices that leave the standard table empty.
var serials = []struct {
	vendor int
	oid    string
}{{cisco, "9.3.6.3.0"}, {hp, "11.2.36.1.1.2.9.0"}, {juniper, "2636.3.1.3.0"}, {mikrotik, "14988.1.1.7.3.0"},
	{12356, "12356.100.1.1.1.0"}, {netgear, "4526.10.1.1.1.4.0"}, {25461, "25461.2.1.2.1.3.0"}}

var boards = map[int]string{netgear: "4526.10.1.1.1.3.0", mikrotik: "14988.1.1.7.9.0"}

// Interface types of the IANA list.
var wired = map[int]bool{6: true, 7: true, 26: true, 62: true, 69: true, 117: true}

const (
	typeWiFi         = 71
	typeFibreChannel = 56
	typeLAG          = 161
	typeLoopback     = 24
)

var (
	virtualRE = regexp.MustCompile(`(?i)^(vlan|vl\d|lo\d|loopback|tun|null|cpu|po\d|port-?channel|ae\d|lag|bond` +
		`|br\d|bridge|switch\d|ifb|dummy|gre|erspan|sit\d|ip6|wg|eth\d+\.\d|veth|docker|virbr|irb|vme|bme|jsrv|pf[eh]-|stack)`)
	lagRE       = regexp.MustCompile(`(?i)^(trk|po|lag)\d`)
	ethernetRE  = regexp.MustCompile(`(?i)^\w*ethernet`)
	entRE       = regexp.MustCompile(`^1\.3\.6\.1\.4\.1\.(\d+)`)
	digitsRE    = regexp.MustCompile(`\d+`)
	junosRE     = regexp.MustCompile(`^[\d, ]+$`)
	wordRE      = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9+/-]{3,}`)
	letterRE    = regexp.MustCompile(`[A-Za-z]`)
	hpePartRE   = regexp.MustCompile(`^(?:J[A-Z]?\d{3,4}[A-Z]|[RS]\d[A-Z]\d\d[A-Z])$`)
	ubiEntRE    = regexp.MustCompile(`^(UBNT|USW?-|ES-\d)`)
	ubiPrefixRE = regexp.MustCompile(`^(Ubiquiti UniFi|UBNT|AC5P) `)
	ubiEdgeRE   = regexp.MustCompile(`^Edge(?:Switch|Point Switch) (\w+)(?:-Port)?(?: (\d+W))?`)
	ubiModelRE  = regexp.MustCompile(`^(US-?\d|USW[- ]|USP-|UDM|UCG|UXG|USG)`)
	ubiTailRE   = regexp.MustCompile(` (\d+\.|Managed|- ).*$`)
	unitRE      = regexp.MustCompile(`^\D*(\d+)/\d+/\d+$`)
	sysMACRE    = regexp.MustCompile(`^System MAC: *`)
)

var jacks = map[int]string{2: "RJ45", 3: "RJ45", 4: "DB-9", 5: "BNC", 8: "SC fiber", 9: "MIC fiber",
	10: "ST fiber", 11: "Telco", 12: "MT-RJ fiber", 13: "HSSDC", 14: "LC fiber"}

// IANA MAU types: 1000BASE-SX and -LX, 10GBASE-SR and -LR
var mauMedia = map[int]string{25: "SX", 26: "SX", 36: "SX", 23: "LX", 24: "LX", 35: "LX"}

// table is a walked column. Its order is the device's.
type table []entry

func num(v value) int       { n, _ := v.(int64); return int(n) }
func octets(v value) []byte { b, _ := v.([]byte); return b }

// byInt keys a column by its index, for tables with a single index.
func (t table) byInt() map[int]value {
	out := map[int]value{}
	for _, e := range t {
		if n, err := strconv.Atoi(e.index); err == nil {
			out[n] = e.v
		}
	}
	return out
}

func part(index string, last bool) int {
	if last {
		index = index[strings.LastIndexByte(index, '.')+1:]
	} else {
		index, _, _ = strings.Cut(index, ".")
	}
	n, _ := strconv.Atoi(index)
	return n
}

// first keys a column by the first part of its index. The first row wins.
func (t table) first() map[int]value {
	out := map[int]value{}
	for _, e := range t {
		if n := part(e.index, false); out[n] == nil {
			out[n] = e.v
		}
	}
	return out
}

// bits lists the bits that are set, most significant first, counted from first.
func bits(mask []byte, first int) (out []int) {
	for i, b := range mask {
		for k := range 8 {
			if b&(0x80>>k) != 0 {
				out = append(out, first+i*8+k)
			}
		}
	}
	return out
}

type scanner struct {
	source
	ctx    context.Context
	failed []string // tables that stopped answering half way
	err    error
}

func (s *scanner) walk(base string) table {
	if s.err != nil {
		return nil
	}
	l, err := s.source.walk(base)
	if s.ctx.Err() != nil {
		s.err = s.ctx.Err()
	}
	if err != nil {
		s.failed = append(s.failed, base)
		return nil
	}
	return l
}

func (s *scanner) get(oid string) value {
	if s.err != nil {
		return nil
	}
	v, err := s.source.get(oid)
	if err != nil {
		s.err = err
	}
	return v
}

func (s *scanner) addresses() map[int][]string {
	type pair struct {
		ip string
		i  int
	}
	found := map[pair]bool{}
	for _, e := range s.walk(mib2 + "4.20.1.2") {
		found[pair{e.index, num(e.v)}] = true
	}
	for _, e := range s.walk(mib2 + "4.34.1.3") {
		n := numbers(e.index)
		if len(n) < 2 || !(n[0] == 1 && n[1] == 4 && len(n) == 6 || n[0] == 2 && n[1] == 16 && len(n) == 18) {
			continue
		}
		var raw []byte
		for _, x := range n[2:] {
			raw = append(raw, byte(x))
		}
		if a, ok := netip.AddrFromSlice(raw); ok {
			found[pair{a.String(), num(e.v)}] = true
		}
	}
	all := slices.SortedFunc(maps.Keys(found), func(a, b pair) int { return cmp.Or(cmp.Compare(a.ip, b.ip), cmp.Compare(a.i, b.i)) })
	out := map[int][]string{}
	for _, p := range all {
		a, err := netip.ParseAddr(p.ip)
		if err != nil || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() || a.IsMulticast() {
			continue
		}
		out[p.i] = append(out[p.i], p.ip)
	}
	return out
}

type vlanInfo struct {
	names  map[int]string
	member map[int]map[int]bool // interface -> VLAN -> tagged
	trunks map[int]bool
}

func validVLAN(v int) bool { return v >= 1 && v <= 4094 }

func (s *scanner) vlans(vendor int) vlanInfo {
	r := vlanInfo{names: map[int]string{}, member: map[int]map[int]bool{}, trunks: map[int]bool{}}
	put := func(i, v int, tagged bool) {
		if r.member[i] == nil {
			r.member[i] = map[int]bool{}
		}
		if _, ok := r.member[i][v]; !ok {
			r.member[i][v] = tagged
		}
	}
	name := func(v int) {
		if _, ok := r.names[v]; !ok {
			r.names[v] = ""
		}
	}
	// The standard tables: VLAN -> bitmap of bridge ports, bridge port -> interface
	const q = mib2 + "17.7.1.4."
	ports := s.walk(mib2 + "17.1.4.1.2").byInt()
	iface := func(p int) int {
		if v, ok := ports[p]; ok {
			return num(v)
		}
		return p
	}
	tags := map[int]value{}
	if vendor == juniper {
		tags = s.walk(ent + "2636.3.40.1.5.1.5.1.5").byInt()
	}
	tag := func(v int) int {
		if t, ok := tags[v]; ok {
			return num(t)
		}
		return v
	}
	for _, e := range s.walk(q + "3.1.1") {
		r.names[tag(part(e.index, true))] = clean(e.v)
	}
	members := func(mask []byte) []int {
		if vendor == juniper && junosRE.Match(mask) { // Junos sends "513,514"
			var out []int
			for _, x := range digitsRE.FindAll(mask, -1) {
				n, _ := strconv.Atoi(string(x))
				out = append(out, n)
			}
			return out
		}
		return bits(mask, 1)
	}
	for _, t := range [][2]string{{"3.1.2", "3.1.4"}, {"2.1.4", "2.1.5"}} { // configured, then current
		egress, bare := s.walk(q+t[0]), map[string]value{}
		for _, e := range s.walk(q + t[1]) {
			bare[e.index] = e.v
		}
		for _, e := range egress {
			v := tag(part(e.index, true))
			if !validVLAN(v) {
				continue
			}
			name(v)
			untagged := members(octets(bare[e.index]))
			for _, p := range members(octets(e.v)) {
				put(iface(p), v, !slices.Contains(untagged, p))
			}
		}
	}
	for _, e := range s.walk(q + "5.1.1") { // the port's own VLAN
		if v, i := num(e.v), iface(part(e.index, true)); validVLAN(v) && len(r.member[i]) == 0 {
			put(i, v, false)
		}
	}
	if vendor == cisco {
		s.ciscoVLANs(&r)
	}
	for _, l := range r.member {
		for v := range l {
			name(v)
		}
	}
	return r
}

// ciscoVLANs reads the tables that classic IOS and NX-OS use instead.
func (s *scanner) ciscoVLANs(r *vlanInfo) {
	for _, e := range s.walk(ent + "9.9.46.1.3.1.1.4") {
		if v := part(e.index, true); v < 1002 || v > 1005 { // these are reserved
			r.names[v] = clean(e.v)
		}
	}
	const t = ent + "9.9.46.1.6.1.1."
	status, state := s.walk(t+"14").byInt(), s.walk(t+"13").byInt()
	for i, v := range status {
		if st := num(state[i]); num(v) == 1 || st == 1 || st == 5 {
			r.trunks[i] = true
		}
	}
	if len(r.trunks) > 0 {
		native := s.walk(t + "5").byInt()
		allowed := map[int]map[int]bool{}
		for i := range r.trunks {
			allowed[i] = map[int]bool{}
		}
		for _, c := range []struct {
			col  string
			base int
		}{{"4", 0}, {"17", 1024}, {"18", 2048}, {"19", 3072}} {
			l := s.walk(t + c.col).byInt()
			for i := range r.trunks {
				for _, v := range bits(octets(l[i]), c.base) {
					allowed[i][v] = true
				}
			}
		}
		for i := range r.trunks {
			nat := 1
			if v, ok := native[i]; ok {
				nat = num(v)
			}
			r.member[i] = map[int]bool{}
			for v := range allowed[i] {
				if _, known := r.names[v]; known {
					r.member[i][v] = v != nat
				}
			}
		}
	}
	voice := s.walk(ent + "9.9.68.1.5.1.1.1").byInt()
	for i, x := range s.walk(ent + "9.9.68.1.2.2.1.2").byInt() {
		v := num(x)
		if r.trunks[i] || !validVLAN(v) {
			continue
		}
		r.member[i] = map[int]bool{v: false}
		if o := num(voice[i]); validVLAN(o) && o != v {
			r.member[i][o] = true
		}
	}
}

type entity struct {
	kind, position                                        int
	descr, name, firmware, software, serial, maker, model string
}

// entities reads the table of physical parts: chassis, modules and so on.
func (s *scanner) entities() []entity {
	const e = mib2 + "47.1.1.1.1."
	kinds := s.walk(e + "5").byInt()
	if len(kinds) == 0 {
		return nil
	}
	col := func(n string) map[int]value { return s.walk(e + n).byInt() }
	descr, position, name, firmware, software := col("2"), col("6"), col("7"), col("9"), col("10")
	serial, maker, model := col("11"), col("12"), col("13")
	var out []entity
	for _, i := range slices.Sorted(maps.Keys(kinds)) {
		out = append(out, entity{num(kinds[i]), num(position[i]), clean(descr[i]), clean(name[i]), clean(firmware[i]),
			clean(software[i]), clean(serial[i]), clean(maker[i]), clean(model[i])})
	}
	return out
}

// modelWords lists the words of a description that could be a model or part number.
func modelWords(s string) []string {
	out := []string{}
	for _, w := range wordRE.FindAllString(s, -1) {
		if digitsRE.MatchString(w) && letterRE.MatchString(w) {
			out = append(out, w)
		}
	}
	return out
}

// ubiquitiModel is the model in a UniFi or EdgeSwitch description, or empty
// if it is another device or vague.
func ubiquitiModel(descr string) string {
	first, _, _ := strings.Cut(descr, ",")
	s := strings.TrimSpace(ubiPrefixRE.ReplaceAllString(first, ""))
	if m := ubiEdgeRE.FindStringSubmatch(s); m != nil {
		if m[2] != "" {
			return "ES-" + m[1] + "-" + m[2]
		}
		return "ES-" + m[1]
	}
	if ubiModelRE.MatchString(s) && !strings.HasPrefix(s, "USW-GigaBit") && !strings.HasPrefix(s, "USW GigaBit") {
		return ubiTailRE.ReplaceAllString(s, "")
	}
	return ""
}

func filter[T any](l []T, keep func(T) bool) []T {
	out := []T{}
	for _, x := range l {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

var signInRE = regexp.MustCompile(`not authentic|unknown user|wrong digest|decrypt`)

// Scan reads a device. step is told what is being read.
func Scan(ctx context.Context, a *Access, step func(string)) (*Device, error) {
	c, err := dial(ctx, a)
	if err != nil {
		return nil, err
	}
	defer c.close()
	s := &scanner{source: c, ctx: ctx}
	d, err := s.scan(a.Address, step)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() || err != nil && (strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "refused")) {
		return nil, fmt.Errorf("the device doesn't answer. Check that SNMP is on, that the community or user is right, and that the device and any firewall allow UDP port %d from this server", a.Port)
	}
	if err != nil && a.Version == "3" && signInRE.MatchString(err.Error()) {
		return nil, errors.New("the device rejected the SNMPv3 user, a password or a protocol")
	}
	if err != nil {
		return nil, fmt.Errorf("SNMP failed: %w", err)
	}
	d.Address = a.Address
	return d, nil
}

func (s *scanner) scan(host string, step func(string)) (*Device, error) {
	step("Reading the device")
	sysOID, sysDescr := s.get(mib2+"1.2.0"), s.get(mib2+"1.1.0")
	contact, name, place := s.get(mib2+"1.4.0"), s.get(mib2+"1.5.0"), s.get(mib2+"1.6.0")
	if s.err != nil {
		return nil, s.err
	}
	if sysOID == nil && sysDescr == nil {
		return nil, errors.New("the device answered, but this community or user can't read anything")
	}
	d := &Device{Name: cmp.Or(clean(name), host), Descr: clean(sysDescr), OID: clean(sysOID), Contact: clean(contact), Location: clean(place),
		Units: []Unit{}, Reference: []string{}, Notes: []string{}}
	if m := entRE.FindStringSubmatch(d.OID); m != nil {
		d.Vendor, _ = strconv.Atoi(m[1])
	}
	ents := s.entities()
	ubi := ubiquitiModel(d.Descr)
	switch d.Vendor {
	case 0, 4413, 8072, 27282: // UniFi switches often identify as their chip maker or as plain Linux
		if ubi != "" || slices.ContainsFunc(ents, func(e entity) bool { return ubiEntRE.MatchString(e.model) }) {
			d.Vendor = ubiquiti
		}
	}
	d.identify(s, ents, ubi)

	step("Reading the interfaces")
	complete, err := d.readPorts(s, step)
	if err != nil {
		return nil, err
	}
	d.VLANsComplete = complete
	for _, e := range ents {
		if d.Software = cmp.Or(e.software, e.firmware); d.Software != "" {
			break
		}
	}
	if len(s.failed) > 0 {
		d.Notes = append(d.Notes, fmt.Sprintf("The device stopped answering for %d of its tables, so some details may be missing.", len(s.failed)))
	}
	return d, s.err
}

// identify finds out manufacturer, model and serial number.
func (d *Device) identify(s *scanner, ents []entity, ubi string) {
	chassis := filter(ents, func(e entity) bool { return e.kind == 3 })
	if len(chassis) == 0 {
		chassis = filter(ents, func(e entity) bool { return e.kind == 11 })
	}
	if named := filter(chassis, func(e entity) bool { return e.model != "" || e.serial != "" }); len(named) > 0 {
		chassis = named
	} else {
		chassis = chassis[:min(1, len(chassis))]
	}
	// A stack: order the units by the number in their name, else by position.
	order := func(e entity) int {
		if l := digitsRE.FindAllString(e.name, -1); len(l) > 0 {
			n, _ := strconv.Atoi(l[len(l)-1])
			return n
		}
		return e.position
	}
	slices.SortStableFunc(chassis, func(a, b entity) int { return cmp.Compare(order(a), order(b)) })
	d.Models = []string{}
	for _, e := range chassis {
		d.Units = append(d.Units, Unit{e.model, e.serial})
		d.Manufacturer, d.Serial = cmp.Or(d.Manufacturer, e.maker), cmp.Or(d.Serial, e.serial)
		if e.model != "" && !strings.HasPrefix(e.model, "UBNT-") {
			d.Models = append(d.Models, e.model)
		}
	}
	d.Folder = d.Manufacturer
	if v, ok := vendors[d.Vendor]; ok {
		d.Manufacturer, d.Folder = v.name, v.folder
	}
	for _, x := range serials {
		if d.Serial == "" && x.vendor == d.Vendor {
			d.Serial = clean(s.get(ent + x.oid))
		}
	}
	d.Serial = sysMACRE.ReplaceAllString(d.Serial, "") // small UniFi switches
	d.Words = modelWords(d.Descr)
	if d.Vendor == juniper { // "Juniper Networks, Inc. ex3400-48p Ethernet Switch, kernel ..."
		for i := range d.Words {
			d.Words[i] = strings.ToUpper(d.Words[i])
		}
	}
	if o := boards[d.Vendor]; o != "" && len(d.Models) == 0 {
		if v := s.get(ent + o); clean(v) != "" {
			d.Models = []string{clean(v)}
		}
	}
	if len(d.Models) == 0 && ubi != "" {
		d.Models = []string{ubi}
	}
	if len(d.Models) > 0 {
		d.Model = d.Models[0]
	} else if len(d.Words) > 0 {
		d.Model = d.Words[0]
	}
	// HPE and Aruba report only a part number (J9776A) as the model.
	if (d.Vendor == hp || d.Vendor == aruba) && !hpePartRE.MatchString(d.Model) {
		if i := slices.IndexFunc(d.Words, hpePartRE.MatchString); i >= 0 {
			d.Model = d.Words[i]
		}
	}
	if hpePartRE.MatchString(d.Model) {
		if i := slices.IndexFunc(d.Words, func(w string) bool { return w != d.Model && strings.Contains(w, "-") }); i >= 0 {
			d.Model += " " + d.Words[i]
		}
	}
	d.Modules = []string{}
	for _, e := range ents {
		if e.kind == 9 && e.model != "" {
			d.Modules = append(d.Modules, e.model)
		}
	}
	slices.Sort(d.Modules)
	d.Modules = slices.Compact(d.Modules)
}

func (d *Device) readPorts(s *scanner, step func(string)) (vlansComplete bool, err error) {
	const i2, ix = mib2 + "2.2.1.", mib2 + "31.1.1.1."
	col := func(oid string) map[int]value { return s.walk(oid).byInt() }
	descr, kinds, mtu, speed := col(i2+"2"), col(i2+"3"), col(i2+"4"), col(i2+"5")
	macs, admin, oper, names := col(i2+"6"), col(i2+"7"), col(i2+"8"), col(ix+"1")
	high, connector, alias := col(ix+"15"), col(ix+"17"), col(ix+"18")
	if s.err != nil {
		return false, s.err
	}
	if len(kinds) == 0 {
		return false, errors.New("the device answered but listed no interfaces. The community or user may be restricted to part of the data")
	}
	kind := map[int]int{}
	for i, k := range kinds {
		kind[i] = num(k)
	}
	// Small UniFi switches list their real ports only in the extended table,
	// and the internals of their Linux system in the normal one.
	var extra []int
	for i, n := range names {
		if _, known := kinds[i]; !known && ethernetRE.Match(octets(n)) {
			extra = append(extra, i)
		}
	}
	if len(extra) > 0 {
		for i, k := range kind {
			if k == 6 {
				kind[i] = 1
			}
		}
		for _, i := range extra {
			kind[i] = 6
		}
	}
	duplex := col(mib2 + "10.7.2.1.19")
	jack, mau := s.walk(mib2+"26.2.2.1.2").first(), s.walk(mib2+"26.2.1.1.3").first()
	attached := col("1.2.840.10006.300.43.1.2.1.1.13")
	ips := s.addresses()
	step("Reading the VLANs")
	before := len(s.failed)
	vl := s.vlans(d.Vendor)
	vlansComplete = len(s.failed) == before
	d.VLANs, d.Bridge = vl.names, len(vl.names) > 0 || len(vl.member) > 0
	honest := false // some devices answer "no connector" for every port
	for _, v := range connector {
		honest = honest || num(v) == 1
	}

	aggregates := map[int]bool{}
	for _, v := range attached {
		aggregates[num(v)] = true
	}
	var ports []*Port
	for _, i := range slices.Sorted(maps.Keys(kind)) {
		k := kind[i]
		p := &Port{Index: i, Descr: clean(descr[i]), Alias: clean(alias[i]), MTU: min(num(mtu[i]), 1<<31-1), Mbit: num(high[i]),
			Admin: num(admin[i]), Oper: num(oper[i]), Duplex: num(duplex[i]), IPs: ips[i], VLANs: vl.member[i], LAG: num(attached[i])}
		p.Name = cmp.Or(clean(names[i]), p.Descr, fmt.Sprintf("port %d", i))
		if p.IPs == nil {
			p.IPs = []string{}
		}
		if p.VLANs == nil {
			p.VLANs = map[int]bool{}
		}
		virtual := virtualRE.MatchString(p.Name) || virtualRE.MatchString(p.Descr) || honest && num(connector[i]) == 2
		switch {
		case k == typeLAG || (k == 53 || k == 54) && lagRE.MatchString(p.Name):
			p.Role = Aggregate
		case wired[k] && !virtual:
			p.Role = Ethernet
		case k == typeFibreChannel:
			p.Role = FibreChannel
		case k == typeWiFi:
			p.Role = WiFi
		case len(p.IPs) > 0 && k == typeLoopback:
			p.Role = Loopback
		case len(p.IPs) > 0:
			p.Role = Virtual
			if _, err := strconv.Atoi(p.Name); err == nil {
				p.Name = "Vlan" + p.Name
			}
		default:
			continue
		}
		if p.Mbit == 0 {
			p.Mbit = num(speed[i]) / 1_000_000
		}
		if m := octets(macs[i]); len(m) == 6 && slices.Max(m) > 0 {
			p.MAC = net.HardwareAddr(m).String()
		}
		p.Trunk = vl.trunks[i]
		if _, listed := vl.member[i]; !p.Trunk && (d.Vendor != cisco || !listed) {
			for _, tagged := range p.VLANs {
				p.Trunk = p.Trunk || tagged
			}
		}
		if s, ok := mau[i].(string); ok {
			p.Media = mauMedia[part(s, true)]
		}
		if j := jacks[num(jack[i])]; j != "" {
			p.Source = "reported by the device"
			if p.Role != WiFi {
				p.Socket = j
			}
		}
		if p.Role == Aggregate && p.Oper != 1 && p.Mbit == 0 && len(p.IPs) == 0 && !aggregates[i] {
			continue // an empty placeholder
		}
		ports = append(ports, p)
	}
	// Some stacks list every port that eight units could have. Drop the units that aren't there.
	unit := func(p *Port) string {
		if m := unitRE.FindStringSubmatch(p.Name); m != nil {
			return m[1]
		}
		return ""
	}
	real := map[string]bool{"": true}
	for _, p := range ports {
		if p.Oper != 6 {
			real[unit(p)] = true
		}
	}
	d.Ports = filter(ports, func(p *Port) bool { return real[unit(p)] })
	return vlansComplete, s.err
}
