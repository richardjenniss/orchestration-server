package vulns

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// Exploited is an entry of CISA's list of flaws that attackers use already.
type Exploited struct {
	Day    string `json:"d"`           // when it was added
	Ransom bool   `json:"r,omitempty"` // used for ransomware
}

// ReadKEV reads that list, and returns when it was made.
func ReadKEV(r io.Reader) (map[string]Exploited, time.Time, error) {
	var x struct {
		Released time.Time `json:"dateReleased"`
		List     []struct {
			ID     string `json:"cveID"`
			Added  string `json:"dateAdded"`
			Ransom string `json:"knownRansomwareCampaignUse"`
		} `json:"vulnerabilities"`
	}
	if err := json.NewDecoder(r).Decode(&x); err != nil || len(x.List) == 0 || !cveRE.MatchString(x.List[0].ID) {
		return nil, time.Time{}, errors.New("this is not CISA's list of exploited vulnerabilities")
	}
	out := map[string]Exploited{}
	for _, v := range x.List {
		out[v.ID] = Exploited{v.Added, v.Ransom == "Known"}
	}
	return out, x.Released, nil
}

// Cycle is a release of a product, and until when it gets updates.
type Cycle struct {
	Name     string `json:"n"`
	Label    string `json:"l,omitempty"`
	End      string `json:"e,omitempty"` // the last day with security updates, such as 2026-10-13
	Ended    bool   `json:"x,omitempty"`
	Extended string `json:"p,omitempty"` // the last day with updates that cost extra
	Latest   string `json:"v,omitempty"`
}

// ReadLifetimes reads the list of all products of endoflife.date.
func ReadLifetimes(r io.Reader) (map[string][]Cycle, time.Time, error) {
	var x struct {
		Made   time.Time `json:"generated_at"`
		Result []struct {
			Name     string `json:"name"`
			Releases []struct {
				Name   string `json:"name"`
				Label  string `json:"label"`
				Ended  bool   `json:"isEol"`
				End    string `json:"eolFrom"`
				Paid   string `json:"eoesFrom"`
				Latest *struct {
					Name string `json:"name"`
				} `json:"latest"`
			} `json:"releases"`
		} `json:"result"`
	}
	bad := errors.New("this is not the list of endoflife.date")
	if err := json.NewDecoder(r).Decode(&x); err != nil || len(x.Result) < 2 {
		return nil, time.Time{}, bad
	}
	out := map[string][]Cycle{}
	for _, p := range x.Result {
		for _, c := range p.Releases {
			y := Cycle{Name: c.Name, Label: strings.TrimSpace(c.Label), End: c.End, Ended: c.Ended, Extended: c.Paid}
			if c.Latest != nil {
				y.Latest = c.Latest.Name
			}
			out[p.Name] = append(out[p.Name], y)
		}
	}
	if len(out) < 2 {
		return nil, time.Time{}, bad
	}
	return out, x.Made, nil
}

// findCycle looks for the release that a version belongs to: 3.12.4 is in 3.12.
func findCycle(l []Cycle, version string) *Cycle {
	for v := version; v != ""; {
		for i := range l {
			if strings.EqualFold(l[i].Name, v) {
				return &l[i]
			}
		}
		i := strings.LastIndexByte(v, '.')
		if i < 0 {
			return nil
		}
		v = v[:i]
	}
	return nil
}
