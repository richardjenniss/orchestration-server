// Package inf reads the .inf files that describe Windows drivers.
package inf

import (
	"encoding/binary"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Driver is what an .inf file says about itself.
type Driver struct {
	Name     string // of the first device that it supports
	Class    string // Net, SCSIAdapter...
	Provider string
	Version  string
	Date     string // 2026-07-22
	Archs    []string
	// IntelIDs are the numbers of Intel's PCI devices that it supports, such as
	// a77f. They tell whether it knows the client's VMD controller.
	IntelIDs []string
}

// X64 says whether the driver is for 64-bit Windows on Intel and AMD processors.
func (d *Driver) X64() bool { return slices.Contains(d.Archs, "amd64") }

// Storage says whether Windows may need the driver to reach its own drive.
func (d *Driver) Storage() bool {
	return strings.EqualFold(d.Class, "SCSIAdapter") || strings.EqualFold(d.Class, "HDC")
}

func decode(b []byte) string {
	if len(b) >= 2 && (b[0] == 0xff && b[1] == 0xfe || b[0] == 0xfe && b[1] == 0xff) {
		var o binary.ByteOrder = binary.LittleEndian
		if b[0] == 0xfe {
			o = binary.BigEndian
		}
		u := make([]uint16, (len(b)-2)/2)
		for i := range u {
			u[i] = o.Uint16(b[2+2*i:])
		}
		return string(utf16.Decode(u))
	}
	s := strings.TrimPrefix(string(b), "\ufeff")
	if utf8.ValidString(s) {
		return s
	}
	r := make([]rune, len(b)) // an old file in a Western code page
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

type entry struct{ key, value string }

var (
	intelRE = regexp.MustCompile(`(?i)PCI\\VEN_8086&DEV_([0-9a-f]{4})`)
	dateRE  = regexp.MustCompile(`^(\d{1,2})/(\d{1,2})/(\d{4})$`)
)

// sections splits the file. Names are in lower case, comments are gone.
func sections(text string) map[string][]entry {
	out, cur := map[string][]entry{}, ""
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		l = strings.TrimSpace(uncomment(l))
		if strings.HasPrefix(l, "[") {
			cur, _, _ = strings.Cut(l[1:], "]")
			cur = strings.ToLower(strings.TrimSpace(cur))
			continue
		}
		if l == "" || cur == "" {
			continue
		}
		k, v, _ := strings.Cut(l, "=")
		out[cur] = append(out[cur], entry{strings.TrimSpace(k), strings.TrimSpace(v)})
	}
	return out
}

func uncomment(l string) string {
	in := false
	for i, r := range l {
		if r == '"' {
			in = !in
		} else if r == ';' && !in {
			return l[:i]
		}
	}
	return l
}

// Parse returns nil when the file does not describe a driver.
func Parse(b []byte) *Driver {
	sec := sections(decode(b))
	strs := map[string]string{}
	for _, e := range sec["strings"] {
		strs[strings.ToLower(e.key)] = strings.Trim(e.value, `"`)
	}
	resolve := func(s string) string {
		s = strings.Trim(strings.TrimSpace(s), `"`)
		if len(s) > 2 && s[0] == '%' && s[len(s)-1] == '%' {
			if v, ok := strs[strings.ToLower(s[1:len(s)-1])]; ok {
				s = v
			}
		}
		return strings.TrimSpace(strings.ToValidUTF8(s, ""))
	}
	d := &Driver{}
	for _, e := range sec["version"] {
		switch strings.ToLower(e.key) {
		case "class":
			d.Class = resolve(e.value)
		case "provider":
			d.Provider = resolve(e.value)
		case "driverver":
			date, ver, _ := strings.Cut(e.value, ",")
			d.Version = resolve(ver)
			if m := dateRE.FindStringSubmatch(resolve(date)); m != nil {
				d.Date = m[3] + "-" + pad(m[1]) + "-" + pad(m[2])
			}
		}
	}
	// Each manufacturer names a section with its devices, and the processors
	// that there are variants of it for: %Intel% = Intel, NTamd64.10.0...22000
	for _, e := range sec["manufacturer"] {
		v := e.value
		if v == "" {
			v = e.key
		}
		f := strings.Split(v, ",")
		base := strings.ToLower(strings.TrimSpace(f[0]))
		names := []string{base}
		if len(f) == 1 {
			d.arch("x86")
		}
		for _, t := range f[1:] {
			t = strings.ToLower(strings.TrimSpace(t))
			if t == "" {
				continue
			}
			names = append(names, base+"."+t)
			a := strings.TrimPrefix(strings.SplitN(t, ".", 2)[0], "nt")
			if a == "" {
				a = "x86"
			}
			d.arch(a)
		}
		for _, n := range names {
			for _, x := range sec[n] {
				if d.Name == "" {
					d.Name = resolve(x.key)
				}
				for _, m := range intelRE.FindAllStringSubmatch(x.value, -1) {
					if id := strings.ToLower(m[1]); !slices.Contains(d.IntelIDs, id) {
						d.IntelIDs = append(d.IntelIDs, id)
					}
				}
			}
		}
	}
	if d.Class == "" && d.Name == "" || len(d.Archs) == 0 {
		return nil
	}
	return d
}

func (d *Driver) arch(a string) {
	if !slices.Contains(d.Archs, a) {
		d.Archs = append(d.Archs, a)
	}
}

func pad(s string) string {
	if len(s) == 1 {
		return "0" + s
	}
	return s
}
