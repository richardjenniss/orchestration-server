package wintemplate

import (
	"encoding/xml"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// task is a scheduled task, as Windows exports it. Its name has the folder: \Backup\Nightly.
// SIDs of accounts in it are replaced by names, as everywhere in a template.
type task struct {
	XML string `json:"xml"`
}

type taskXML struct {
	Triggers struct {
		All []struct {
			XMLName xml.Name
			Start   string `xml:"StartBoundary"`
			User    string `xml:"UserId"`
			Enabled string `xml:"Enabled"`
			Repeat  string `xml:"Repetition>Interval"`
			Day     *struct {
				Interval string `xml:"DaysInterval"`
			} `xml:"ScheduleByDay"`
			Week *struct {
				Interval string `xml:"WeeksInterval"`
				Days     struct {
					All []struct{ XMLName xml.Name } `xml:",any"`
				} `xml:"DaysOfWeek"`
			} `xml:"ScheduleByWeek"`
			Month    *struct{} `xml:"ScheduleByMonth"`
			MonthDay *struct{} `xml:"ScheduleByMonthDayOfWeek"`
		} `xml:",any"`
	} `xml:"Triggers"`
	Principals []struct {
		User  string `xml:"UserId"`
		Group string `xml:"GroupId"`
		Logon string `xml:"LogonType"`
		Level string `xml:"RunLevel"`
	} `xml:"Principals>Principal"`
	Enabled string `xml:"Settings>Enabled"`
	Actions struct {
		Exec []struct {
			Command string `xml:"Command"`
			Args    string `xml:"Arguments"`
			Dir     string `xml:"WorkingDirectory"`
		} `xml:"Exec"`
		Other []struct{ XMLName xml.Name } `xml:",any"`
	} `xml:"Actions"`
}

var xmlHead = regexp.MustCompile(`^\s*<\?xml[^>]*\?>`)

func (t *task) parse() (*taskXML, error) {
	var x taskXML
	if err := xml.Unmarshal([]byte(xmlHead.ReplaceAllString(t.XML, "")), &x); err != nil {
		return nil, errors.New("its description can't be read")
	}
	return &x, nil
}

func (t *task) check() error {
	if len(t.XML) > 1<<20 {
		return errors.New("its description is too long")
	}
	_, err := t.parse()
	return err
}

func (t *task) facts() []Fact {
	x, err := t.parse()
	if err != nil {
		return nil
	}
	var run, when, as []string
	for _, e := range x.Actions.Exec {
		run = append(run, strings.TrimSpace(e.Command+" "+e.Args))
	}
	for _, o := range x.Actions.Other {
		run = append(run, o.XMLName.Local)
	}
	for _, g := range x.Triggers.All {
		at := ""
		if _, h, ok := strings.Cut(g.Start, "T"); ok && len(h) >= 5 {
			at = " at " + h[:5]
		}
		w := map[string]string{"LogonTrigger": "When somebody signs in", "BootTrigger": "When Windows starts", "RegistrationTrigger": "When it is created", "TimeTrigger": "Once" + at, "EventTrigger": "On an event", "IdleTrigger": "When the computer is idle", "SessionStateChangeTrigger": "When a session changes"}[g.XMLName.Local]
		switch {
		case g.Day != nil:
			w = "Every day" + at
			if g.Day.Interval != "" && g.Day.Interval != "1" {
				w = "Every " + g.Day.Interval + " days" + at
			}
		case g.Week != nil:
			var d []string
			for _, y := range g.Week.Days.All {
				d = append(d, y.XMLName.Local)
			}
			w = "Every " + strings.Join(d, ", ") + at
			if g.Week.Interval != "" && g.Week.Interval != "1" {
				w += ", every " + g.Week.Interval + " weeks"
			}
		case g.Month != nil || g.MonthDay != nil:
			w = "On days of the month" + at
		}
		if w == "" {
			w = g.XMLName.Local
		}
		if g.Repeat != "" {
			w += ", again every " + strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(g.Repeat, "PT"), "P"))
		}
		if g.Enabled == "false" {
			w += " (off)"
		}
		when = append(when, w)
	}
	for _, p := range x.Principals {
		as = append(as, who(p.User+p.Group))
	}
	return []Fact{{"Runs", strings.Join(run, "; ")}, {"When", strings.Join(when, "; ")}, {"Runs as", strings.Join(as, ", ")}, {"Turned on", yes(x.Enabled != "false")}}
}

func (t *task) warning(string) string {
	x, err := t.parse()
	if err != nil {
		return ""
	}
	if slices.ContainsFunc(x.Actions.Exec, func(e struct {
		Command string `xml:"Command"`
		Args    string `xml:"Arguments"`
		Dir     string `xml:"WorkingDirectory"`
	}) bool {
		return secretRE.MatchString(e.Args)
	}) {
		return "Its command may contain a password. Look at it before you use or share this template."
	}
	for _, p := range x.Principals {
		if p.Logon == "Password" {
			return "It runs as " + who(p.User) + " with a saved password, which is not in the template. It is turned off on the new server until you enter the password there."
		}
	}
	return ""
}

var (
	taskPathRE = regexp.MustCompile(`(<(?:Command|Arguments|WorkingDirectory)>)([^<]*)`)
	taskUserRE = regexp.MustCompile(`(<(?:UserId|GroupId)>)([^<]*)`)
	driveRE    = regexp.MustCompile(`(^|[\s"'=;,(]|&quot;)([A-Za-z]:\\)`)
)

func (t *task) rewrite(m *Mapping) {
	sub := func(re *regexp.Regexp, f func(string) string) {
		t.XML = re.ReplaceAllStringFunc(t.XML, func(s string) string { x := re.FindStringSubmatch(s); return x[1] + f(x[2]) })
	}
	sub(taskUserRE, m.Account)
	sub(taskPathRE, func(s string) string {
		return driveRE.ReplaceAllStringFunc(s, func(d string) string { return d[:len(d)-3] + m.Path(d[len(d)-3:]) })
	})
}

func (t *task) folders() (out []string) {
	for _, x := range taskPathRE.FindAllStringSubmatch(t.XML, -1) {
		for _, d := range driveRE.FindAllStringSubmatch(x[2], -1) {
			out = append(out, d[2])
		}
	}
	return
}

// rule is a firewall rule that somebody made. Those of Windows itself are not in a template.
type rule struct {
	Label       string       `json:"label"`
	Description string       `json:"description"`
	In          bool         `json:"in"`
	Allow       bool         `json:"allow"`
	Enabled     bool         `json:"enabled"`
	Profile     string       `json:"profile"` // Any, or Domain, Private
	Protocol    string       `json:"protocol"`
	Local       list[string] `json:"localPorts"`
	Remote      list[string] `json:"remotePorts"`
	ICMP        list[string] `json:"icmp"`
	From        list[string] `json:"localAddresses"`
	To          list[string] `json:"remoteAddresses"`
	Program     string       `json:"program"`
	Service     string       `json:"service"`
	Interface   string       `json:"interface"`
	Edge        string       `json:"edge"`
}

func notAny(l []string) string {
	if len(l) == 1 && strings.EqualFold(l[0], "Any") {
		return ""
	}
	return strings.Join(sorted(l), ", ")
}

func (r *rule) check() error {
	return errors.Join(oneLine(r.Label, r.Description, r.Profile, r.Protocol, r.Program, r.Service, r.Interface, r.Edge), oneLine(slices.Concat(r.Local, r.Remote, r.ICMP, r.From, r.To)...))
}
func (r *rule) title(string) string { return "Rule " + r.Label }
func (r *rule) facts() []Fact {
	dir, do := "Out", "Block"
	if r.In {
		dir = "In"
	}
	if r.Allow {
		do = "Allow"
	}
	return []Fact{{"Direction", dir}, {"Action", do}, {"Turned on", yes(r.Enabled)}, {"Networks", r.Profile}, {"Protocol", r.Protocol}, {"Ports of this server", notAny(r.Local)}, {"Ports of the other side", notAny(r.Remote)}, {"ICMP", notAny(r.ICMP)},
		{"Addresses of this server", notAny(r.From)}, {"Addresses of the other side", notAny(r.To)}, {"Program", notAny([]string{r.Program})}, {"Service", notAny([]string{r.Service})}, {"Description", r.Description}}
}
func (r *rule) rewrite(m *Mapping) {
	m.paths(&r.Program)
	each(r.From, func(a string) string {
		if to := m.Addresses[a]; to != "" {
			return to
		}
		return a
	})
}
func (r *rule) folders() []string { return []string{r.Program} }
