package vulns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Life says until when a model of hardware is sold and supported. Few makers
// give that out in a way that a program can read, so people enter it, paste
// it from the maker's page, or the server asks Cisco.
type Life struct {
	Maker   string `json:"maker"`
	Model   string `json:"model"`             // * stands for anything
	Sale    string `json:"sale,omitempty"`    // the last day that it was sold, such as 2026-10-13
	Support string `json:"support,omitempty"` // the last day with support
	Fixes   string `json:"fixes,omitempty"`   // the last day that flaws in its software are fixed
	Note    string `json:"note,omitempty"`
}

// Last is the day that counts for security.
func (l *Life) Last() string {
	if l.Fixes != "" {
		return l.Fixes
	}
	return l.Support
}

func plainModel(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '*' || r == '+' {
			return r
		}
		return -1
	}, strings.ToLower(s))
}

var hwRE = regexp.MustCompile(`(?i)-(hw|k9|us|eu|uk|ww)$`)

// SameMaker reports whether two names mean the same company: Cisco and Cisco Systems, Inc.
func SameMaker(a, b string) bool {
	x, y := Key(a), Key(b)
	fx, _, _ := strings.Cut(x, "_")
	fy, _, _ := strings.Cut(y, "_")
	alias := map[string]string{"hewlett": "hp", "hpe": "hp", "aruba": "hp", "meraki": "cisco"}
	n := func(s string) string {
		if t := alias[s]; t != "" {
			return t
		}
		return s
	}
	return fx != "" && n(fx) == n(fy)
}

// FindLife returns the entry for a model: one with the same name before one with a *.
func FindLife(l []Life, maker string, models ...string) *Life {
	var best *Life
	for i := range l {
		if !SameMaker(l[i].Maker, maker) {
			continue
		}
		w := plainModel(hwRE.ReplaceAllString(l[i].Model, ""))
		for _, m := range models {
			m := plainModel(hwRE.ReplaceAllString(m, ""))
			if m == "" || w == "" {
				continue
			}
			if m == w || w == "meraki"+m || m == "meraki"+w {
				return &l[i]
			}
			if strings.Contains(w, "*") && best == nil {
				q := regexp.QuoteMeta(w)
				if ok, _ := regexp.MatchString("^"+strings.ReplaceAll(q, `\*`, ".*")+"$", m); ok {
					best = &l[i]
				}
			}
		}
	}
	return best
}

var dateForms = []string{"2006-01-02", "Jan 2, 2006", "January 2, 2006", "2 Jan 2006", "2 January 2006", "Jan 2 2006", "January 2 2006", "2-Jan-2006", "02.01.2006", "2006/01/02", "1/2/2006"}

// ReadDate understands the ways in which makers write a day.
func ReadDate(s string) (string, bool) {
	s = strings.Join(strings.Fields(strings.NewReplacer(".,", ",", "Sept ", "Sep ", "Sept.", "Sep").Replace(strings.TrimSpace(s))), " ")
	for _, f := range dateForms {
		if t, err := time.Parse(f, s); err == nil {
			return t.Format("2006-01-02"), true
		}
	}
	return "", false
}

// ReadLives reads a table that was copied from a web page or a spreadsheet: a
// model and up to three dates in each line. Of three, the first is when the
// end was announced, as on the page of Cisco Meraki.
func ReadLives(maker, text string) (out []Life, skipped []string, err error) {
	if maker = strings.Join(strings.Fields(maker), " "); maker == "" {
		return nil, nil, errors.New("enter the maker")
	}
	wide := regexp.MustCompile(`\s{2,}`)
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var cells []string
		switch {
		case strings.Contains(line, "\t"):
			cells = strings.Split(line, "\t")
		case strings.Contains(line, ";"):
			cells = strings.Split(line, ";")
		case wide.MatchString(strings.TrimSpace(line)):
			cells = wide.Split(strings.TrimSpace(line), -1)
		default:
			cells = splitCSV(line)
		}
		var dates []string
		for _, c := range cells[1:] {
			if d, ok := ReadDate(strings.Trim(c, `" `)); ok {
				dates = append(dates, d)
			}
		}
		model := strings.Join(strings.Fields(strings.Trim(cells[0], `" `)), " ")
		if len(dates) == 0 || model == "" || len(model) > 200 {
			skipped = append(skipped, clip(strings.TrimSpace(line), 80))
			continue
		}
		l := Life{Maker: maker, Support: dates[len(dates)-1]}
		if len(dates) > 1 {
			l.Sale = dates[len(dates)-2]
		}
		for _, m := range strings.FieldsFunc(model, func(r rune) bool { return r == ',' || r == '/' }) { // several in a line
			if l.Model = strings.TrimSpace(m); l.Model != "" {
				out = append(out, l)
			}
		}
	}
	if len(out) == 0 {
		return nil, skipped, errors.New("no line has a model and a date")
	}
	return out, skipped, nil
}

// splitCSV keeps commas that are inside quotes or a date: MR33,"Jul 21, 2026".
func splitCSV(s string) (out []string) {
	var b strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ',' && !quoted:
			out = append(out, b.String())
			b.Reset()
		default:
			b.WriteRune(r)
		}
	}
	return append(out, b.String())
}

// Cisco asks its Support API for the end of life of products. A customer with
// a service contract gets the ID and the secret at apiconsole.cisco.com.
type Cisco struct {
	ID, Secret string
	Client     *http.Client
	TokenURL   string // for tests
	BaseURL    string
}

const (
	ciscoToken = "https://id.cisco.com/oauth2/default/v1/token"
	ciscoBase  = "https://apix.cisco.com"
	ciscoMost  = 20 // models in a question
)

// Lives returns what Cisco knows about the models. One that is missing has no announced end.
func (c *Cisco) Lives(ctx context.Context, models []string) ([]Life, error) {
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	base := c.BaseURL
	if base == "" {
		base = ciscoBase
	}
	var out []Life
	for l := range slices.Chunk(models, ciscoMost) {
		for page := 1; page <= 20; page++ {
			q, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/supporttools/eox/rest/5/EOXByProductID/%d/%s", base, page, url.PathEscape(strings.Join(l, ","))), nil)
			if err != nil {
				return nil, err
			}
			q.Header.Set("Authorization", "Bearer "+token)
			q.Header.Set("Accept", "application/json")
			type day struct {
				Value string `json:"value"`
			}
			var x struct {
				Page struct {
					Last int `json:"LastIndex"`
				} `json:"PaginationResponseRecord"`
				Records []struct {
					ID      string `json:"EOLProductID"`
					Asked   string `json:"EOXInputValue"`
					Sale    day    `json:"EndOfSaleDate"`
					Fixes   day    `json:"EndOfSecurityVulSupportDate"`
					Support day    `json:"LastDateOfSupport"`
					Next    struct {
						ID string `json:"MigrationProductId"`
					} `json:"EOXMigrationDetails"`
				} `json:"EOXRecord"`
			}
			if err := c.do(q, &x); err != nil {
				return nil, err
			}
			for _, r := range x.Records {
				date := func(s string) string { d, _ := ReadDate(s); return d }
				y := Life{Maker: "Cisco", Model: r.ID, Sale: date(r.Sale.Value), Fixes: date(r.Fixes.Value), Support: date(r.Support.Value)}
				if y.Model == "" || y.Sale+y.Fixes+y.Support == "" {
					continue
				}
				if r.Next.ID != "" {
					y.Note = "Cisco suggests " + clip(r.Next.ID, 100) + " instead"
				}
				out = append(out, y)
			}
			if page >= x.Page.Last {
				break
			}
		}
	}
	return out, nil
}

func (c *Cisco) token(ctx context.Context) (string, error) {
	u := c.TokenURL
	if u == "" {
		u = ciscoToken
	}
	q, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(url.Values{"grant_type": {"client_credentials"}, "client_id": {c.ID}, "client_secret": {c.Secret}}.Encode()))
	if err != nil {
		return "", err
	}
	q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var x struct {
		Token string `json:"access_token"`
	}
	if err := c.do(q, &x); err != nil {
		return "", err
	}
	if x.Token == "" {
		return "", errors.New("Cisco gave no access. Check the ID and the secret")
	}
	return x.Token, nil
}

func (c *Cisco) do(q *http.Request, to any) error {
	p, err := c.Client.Do(q)
	if err != nil {
		return fmt.Errorf("Cisco can't be reached: %w", err)
	}
	defer p.Body.Close()
	switch {
	case p.StatusCode == http.StatusUnauthorized, p.StatusCode == http.StatusBadRequest, p.StatusCode == http.StatusForbidden:
		return errors.New("Cisco refused the ID and the secret, or they are not allowed to use the EoX API")
	case p.StatusCode != http.StatusOK:
		return fmt.Errorf("Cisco answered %s", p.Status)
	}
	if err := json.NewDecoder(io.LimitReader(p.Body, 16<<20)).Decode(to); err != nil {
		return errors.New("Cisco's answer can't be read")
	}
	return nil
}
