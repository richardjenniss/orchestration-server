package vulns

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// Device is a switch, router or access point, as SNMP describes it.
type Device struct {
	Vendor   int      `json:"vendor"` // enterprise number
	Maker    string   `json:"maker"`
	Model    string   `json:"model"`
	Models   []string `json:"models,omitempty"` // of all its units
	Serial   string   `json:"serial,omitempty"`
	Software string   `json:"software"`
	Descr    string   `json:"descr"`
}

// software is the operating system of a device.
type software struct {
	title  string
	vendor int
	descr  *regexp.Regexp // of the description, its first group is the version
	in     []string
	life   string
}

func sys(vendor int, title, re, life string, in ...string) software {
	return software{title: title, vendor: vendor, descr: regexp.MustCompile(re), in: keys(in), life: life}
}

var deviceSystems = []software{
	sys(9, "Cisco IOS XE", `(?is)ios[- ]?xe.*?version ([\w.()]+)`, "cisco-ios-xe", "cisco:ios_xe", "cisco:ios_xe_software"),
	sys(9, "Cisco NX-OS", `(?is)nx-os.*?version ([\w.()]+)`, "", "cisco:nx_os", "cisco:nx_os_software"),
	sys(9, "Cisco ASA", `(?is)adaptive security appliance.*?version ([\w.()]+)`, "", "cisco:adaptive_security_appliance_software", "cisco:adaptive_security_appliance", "cisco:secure_firewall_adaptive_security_appliance_software"),
	sys(9, "Cisco IOS", `(?is)ios.*?software.*?version ([\w.()]+)`, "", "cisco:ios", "cisco:ios_software"),
	sys(14988, "RouterOS", `(?i)routeros (?:v|version )?(\d[\w.]*)`, "routeros", "mikrotik:routeros"),
	sys(12356, "FortiOS", `(?i)\bv?(\d+\.\d+\.\d+)`, "fortios", "fortinet:fortios"),
	sys(25461, "PAN-OS", `(?i)pan-?os.*?(\d+\.\d+[\w.-]*)`, "pan-os", "paloaltonetworks:pan_os", "palo_alto_networks:pan_os"),
	sys(2636, "Junos OS Evolved", `(?is)junos.*?evo.*?(\d+\.\d+[RXSF]\w[\w.-]*)`, "", "juniper:junos_os_evolved", "juniper_networks:junos_os_evolved"),
	sys(2636, "Junos OS", `(?is)junos.*?(\d+\.\d+[RXSF]\w[\w.-]*)`, "", "juniper:junos", "juniper_networks:junos_os"),
	sys(30065, "Arista EOS", `(?is)eos.*?version (\d+\.\d+[\w.]*)`, "", "arista:eos", "arista_networks:eos"),
	sys(47196, "AOS-CX", `(?i)\b[A-Z]{2}\.(\d+\.\d+\.\w+)`, "", "arubanetworks:arubaos_cx", "hpe:arubaos_cx", "hewlett_packard_enterprise:aos_cx", "hewlett_packard_enterprise:arubaos_cx"),
	sys(14823, "ArubaOS", `(?is)arubaos.*?version (\d+\.\d+[\w.]*)`, "", "arubanetworks:arubaos", "hpe:arubaos", "hewlett_packard_enterprise:arubaos"),
	sys(8741, "SonicOS", `(?i)sonicos.*?(\d+\.\d+[\w.-]*)`, "", "sonicwall:sonicos"),
}

var firstVersionRE = regexp.MustCompile(`\d+(?:\.\d+)+[\w.()-]*`)

func (c *collector) device(d *Device) {
	c.r.Programs++
	all := d.Descr + "\n" + d.Software
	if strings.Contains(strings.ToLower(d.Maker+" "+d.Descr), "meraki") {
		c.r.Notes = append(c.r.Notes, "Cisco Meraki updates its devices from the cloud, and SNMP doesn't tell the version. See the Meraki dashboard for it.")
		return
	}
	for _, s := range deviceSystems {
		if s.vendor != d.Vendor {
			continue
		}
		text := all
		if s.vendor == 12356 { // only the software field has it
			text = d.Software + "\n" + d.Descr
		}
		m := s.descr.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		v := strings.Trim(m[1], ".,")
		if s.life != "" {
			c.ends(KindSystem, s.title+" "+v, s.life, strings.Join(noZeros(v), "."))
		}
		c.jobs = append(c.jobs, &job{m: c.m, kind: KindSystem, title: s.title, version: v, in: s.in, sure: true})
		return
	}
	// For everything else the firmware is listed by the name of the model.
	v := firstVersionRE.FindString(d.Software)
	maker := Key(d.Maker)
	if v == "" || d.Model == "" || maker == "" {
		c.r.Notes = append(c.r.Notes, "The device does not tell a version of its software that can be compared.")
		return
	}
	var in []string
	for _, m := range append([]string{d.Model}, d.Models...) {
		k := short(maker, Key(m))
		for _, x := range []string{k + "_firmware", k} {
			if k != "" && !slices.Contains(in, x) {
				in = append(in, x)
			}
		}
	}
	c.jobs = append(c.jobs, &job{m: c.m, kind: KindProgram, title: "Firmware of " + cmp.Or(d.Model, d.Maker), version: v, in: in, maker: maker})
}

// noZeros turns 17.09.04a into 17, 9, 4a.
func noZeros(v string) []string {
	l := strings.Split(v, ".")
	for i, p := range l {
		if t := strings.TrimLeft(p, "0"); t != "" {
			l[i] = t
		} else {
			l[i] = "0"
		}
	}
	return l
}
