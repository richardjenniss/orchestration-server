package server

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/vulns"
)

// Reports about known vulnerabilities and ends of support: one for everything
// (ReportVulns), and one for each machine (ReportVulns, a dash and its key).

const vulnNotice = "Only versions were compared with public lists. A flaw that is listed here may be out of reach on this machine, and one that nobody has published is missing. This product uses data from the NVD API but is not endorsed or certified by the NVD."

func (s *Server) vulnReport(st *State, kind string, day func(time.Time) string) (*Document, error) {
	d := &Document{At: time.Now(), Title: "Vulnerabilities"}
	key, one := strings.CutPrefix(kind, ReportVulns+"-")
	if one {
		i := slices.IndexFunc(st.vulnTargets(), func(t vulnTarget) bool { return t.Key == key })
		if i < 0 {
			return nil, errors.New("no such machine")
		}
		t := st.vulnTargets()[i]
		a, err := s.vuln.cur.get(key)
		if err != nil {
			return nil, err
		}
		if d.About = t.Name; t.Client != 0 {
			c := st.client(t.Client)
			if d.About = fmt.Sprintf("Client %d (%s)", c.ID, c.Name); t.Kind != vulnPC {
				d.About = t.Name + ", on client " + reportName(c)
			}
		}
		d.Sections = a.sections(day)
		return d, nil
	}
	if kind != ReportVulns {
		return nil, errors.New("no such report")
	}
	x := DocSection{Title: "Machines", Text: vulnNotice, Head: []string{"Machine", "System", "Programs to update now", "Critical", "High", "Used in attacks", "Updates until", "Hardware support until"}, Empty: "Nothing was checked yet."}
	fix := DocSection{Title: "What to do first", Text: "These flaws are used in attacks, or are critical and have a fix.", Head: []string{"Machine", "Program", "Installed", "Update to", "Flaws"}, Empty: "Nothing is urgent."}
	ends := DocSection{Title: "No updates any more, or not for long", Head: []string{"Machine", "What", "Until"}, Empty: "Nothing."}
	not := DocSection{Title: "Not checked", Head: []string{"Machine"}, Empty: "Every machine was checked."}
	for _, v := range s.vulnList() {
		who := v.Name
		if v.Client != 0 {
			if who = reportName(st.client(v.Client)); v.Kind != vulnPC {
				who += ", " + v.Name
			}
		}
		a, err := s.vuln.cur.get(v.Key)
		if err != nil || a.Result == nil {
			not.Rows = append(not.Rows, []string{who})
			continue
		}
		until := ""
		for _, e := range a.Result.Ends {
			if slices.ContainsFunc(a.Systems, func(w proto.Windows) bool { return e.What == vulns.SystemName(&w) }) {
				until = endWord(e.Date, e.Ended)
			}
		}
		x.Rows = append(x.Rows, []string{who, cmp.Or(a.system(), v.Model), fmt.Sprint(a.Urgent), fmt.Sprint(a.Counts.Critical), fmt.Sprint(a.Counts.High), fmt.Sprint(a.Counts.Exploited), cmp.Or(until, "Unknown"), a.Life.word()})
		for i := range a.Result.Findings {
			f := &a.Result.Findings[i]
			n := 0
			for j := range f.Vulns {
				if urgent(f, &f.Vulns[j]) {
					n++
				}
			}
			if n > 0 {
				fix.Rows = append(fix.Rows, []string{who, f.Name, f.Version, cmp.Or(f.Fixed, "No fix is known"), fmt.Sprint(n)})
			}
		}
		for _, e := range v.Ends {
			ends.Rows = append(ends.Rows, []string{who, e.What, endWord(e.Date, e.Ended)})
		}
		if l := a.Life; l != nil && (l.Ended || soon(l.Date, time.Now(), 180)) {
			ends.Rows = append(ends.Rows, []string{who, "Hardware " + l.Model, endWord(l.Date, l.Ended)})
		}
	}
	d.Sections = []DocSection{x, fix, ends, not}
	return d, nil
}

func endWord(date string, over bool) string {
	switch {
	case date == "" && over:
		return "Over"
	case over:
		return "Over since " + date
	}
	return date
}

func (h *HardwareLife) word() string {
	switch {
	case h == nil:
		return "" // a VM has none
	case h.Source == "" || h.Date == "":
		return "Unknown"
	}
	return endWord(h.Date, h.Ended)
}

func (a *Assessment) sections(day func(time.Time) string) []DocSection {
	facts := [][2]string{{"System", a.system()}}
	if x := a.Device; x != nil {
		facts = append(facts, [2]string{"Model", strings.TrimSpace(x.Maker + " " + x.Model)}, [2]string{"Serial number", x.Serial})
	} else if h := a.Hardware; h != nil {
		facts = append(facts, [2]string{"Model", strings.TrimSpace(h.Manufacturer + " " + h.Model)}, [2]string{"Serial number", h.Serial})
	}
	facts = append(facts, [2]string{"Software read", day(a.Read)}, [2]string{"Compared", day(a.Checked)}, [2]string{"Lists from", day(a.Data)}, [2]string{"Last attempt to read it", a.Missed})
	if a.Life != nil {
		facts = append(facts, [2]string{"Hardware support until", a.Life.word()}, [2]string{"Note on the hardware", a.Life.Note})
	}
	out := []DocSection{{Facts: facts, Text: vulnNotice}}
	if a.Result == nil {
		return out
	}
	x := DocSection{Title: "Programs with known vulnerabilities", Head: []string{"Program", "Installed", "Update to", "Critical", "High", "Other", "Used in attacks", "Match"}, Empty: "No known vulnerabilities were found."}
	y := DocSection{Title: "The most important ones", Head: []string{"Number", "Program", "Score", "Used in attacks", "What"}}
	for i := range a.Result.Findings {
		f := &a.Result.Findings[i]
		sure := "Confirmed"
		if !f.Sure {
			sure = "Possible"
		}
		c := f.Counts
		x.Rows = append(x.Rows, []string{f.Name, f.Version, cmp.Or(f.Fixed, "No fix is known"), fmt.Sprint(c.Critical), fmt.Sprint(c.High), fmt.Sprint(c.Medium + c.Low + c.Unrated), fmt.Sprint(c.Exploited), sure})
		for j := range f.Vulns {
			if v := &f.Vulns[j]; urgent(f, v) && len(y.Rows) < 60 {
				used := ""
				if v.Exploited {
					used = "Yes"
				}
				y.Rows = append(y.Rows, []string{v.ID, f.Name, fmt.Sprintf("%.1f", v.Score), used, clip(v.Text, 300)})
			}
		}
	}
	out = append(out, x)
	if len(y.Rows) > 0 {
		out = append(out, y)
	}
	e := DocSection{Title: "Support of the software", Head: []string{"What", "Updates until", "Paid updates until", "Newest version", "Source"}, Empty: "No dates are known."}
	for _, n := range a.Result.Ends {
		e.Rows = append(e.Rows, []string{n.What, endWord(n.Date, n.Ended), n.Paid, n.Latest, n.Source})
	}
	out = append(out, e)
	if h := a.Hardware; h != nil && !h.Virtual {
		out = append(out, recordSection(h))
	}
	if l := append(slices.Clone(a.Notes), a.Result.Notes...); len(l) > 0 {
		out = append(out, DocSection{Title: "Notes", Text: strings.Join(l, "\n")})
	}
	return out
}

// recordSection is the hardware as it was read for the check.
func recordSection(h *proto.Hardware) DocSection {
	each := func(n int, f func(int) string) string {
		var l []string
		for i := range n {
			if t := strings.Join(strings.Fields(f(i)), " "); t != "" {
				l = append(l, t)
			}
		}
		return strings.Join(l, "\n")
	}
	return DocSection{Title: "Hardware", Facts: [][2]string{
		{"Mainboard", strings.TrimSpace(h.Board.Vendor + " " + h.Board.Model)},
		{"Firmware", strings.Join(strings.Fields(h.BIOS.Vendor+" "+h.BIOS.Version+" "+h.BIOS.Date), " ")},
		{"Processor", each(len(h.CPUs), func(i int) string {
			return fmt.Sprintf("%s, %d cores, %d threads", h.CPUs[i].Name, h.CPUs[i].Cores, h.CPUs[i].Threads)
		})},
		{"Memory", each(len(h.Memory), func(i int) string {
			m := h.Memory[i]
			return fmt.Sprintf("%s: %s %s %s %s", m.Slot, sizeText(uint64(m.MiB)<<20), m.Type, m.Vendor, m.Part)
		})},
		{"Drives", each(len(h.Disks), func(i int) string {
			x := h.Disks[i]
			return fmt.Sprintf("%s %s %s %s", x.Model, sizeText(uint64(x.MiB)<<20), x.Kind, x.Serial)
		})},
		{"Graphics", each(len(h.GPUs), func(i int) string { return h.GPUs[i].Vendor + " " + h.GPUs[i].Name })},
		{"Network", each(len(h.Ports), func(i int) string { return h.Ports[i].Name + " " + h.Ports[i].MAC })},
	}}
}
