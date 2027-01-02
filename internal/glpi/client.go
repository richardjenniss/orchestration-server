// Package glpi writes assets to a GLPI server through its legacy REST API.
package glpi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Login is how to reach a GLPI server.
type Login struct {
	Address     string `json:"address"` // a name, an address or a URL
	User        string `json:"user"`
	Password    string `json:"password"`
	AppToken    string `json:"appToken"`
	CACert      string `json:"caCert"`         // PEM, trusted besides the usual authorities
	Fingerprint string `json:"fingerprint"`    // SHA-256 of the one certificate to accept
	AllowHTTP   bool   `json:"allowHttp"`      // send the password without encryption
	Link        string `json:"link,omitempty"` // what people open, when it is not Address
	Entity      int    `json:"entity"`         // where new entries go, -1 for the account's first entity
}

// Error is an answer of the API that reports a failure.
type Error struct {
	Code    string
	Message string
	Status  int
}

var hints = map[string]string{
	"ERROR_LOGIN_WITH_CREDENTIALS_DISABLED": `GLPI doesn't allow this sign-in. In GLPI, under Setup > General > API, turn on "Enable login with credentials"`,
	"ERROR_NOT_ALLOWED_IP":                  "GLPI refuses this server's address. In GLPI, under Setup > General > API, add an API client whose IPv4 range includes it",
	"ERROR_GLPI_LOGIN":                      "GLPI rejected the user name or password",
	"ERROR_APP_TOKEN_PARAMETERS_MISSING":    "GLPI wants an application token. It is in GLPI under Setup > General > API, in the API client for this server",
	"ERROR_WRONG_APP_TOKEN_PARAMETER":       "GLPI rejected the application token. It is in GLPI under Setup > General > API, in the API client for this server",
	"ERROR_SESSION_TOKEN_INVALID":           "GLPI ended the session",
	"ERROR_RIGHT_MISSING":                   "the GLPI account doesn't have the right to do this",
}

func (e *Error) Error() string {
	if h := hints[e.Code]; h != "" {
		return h
	}
	m := strings.Join(strings.Fields(tagRE.ReplaceAllString(html.UnescapeString(e.Message), " ")), " ")
	if m == "" {
		return "GLPI answered " + e.Code
	}
	return "GLPI answered: " + m
}

var tagRE = regexp.MustCompile(`<[^>]*>`)

// errConnection is wrapped by every failure to reach the server.
var errConnection = errors.New("GLPI can't be reached")

// fatal reports whether going on with other items makes no sense.
func fatal(err error) bool {
	var e *Error
	return errors.Is(err, errConnection) || errors.As(err, &e) && e.Code == "ERROR_SESSION_TOKEN_INVALID"
}

// CertError says that the server's certificate is not trusted.
type CertError struct {
	Host        string
	Fingerprint string
	Reason      string
}

func (e *CertError) Error() string {
	return fmt.Sprintf("the certificate of %s is not trusted: %s", e.Host, e.Reason)
}

// PlainError says that the server only answers without encryption.
type PlainError struct{ Base string }

func (e *PlainError) Error() string {
	return "GLPI answers at " + e.Base + " only, without encryption, so its password would cross the network in clear text"
}

type Client struct {
	base     string
	shown    string // Login.Link
	http     *http.Client
	token    string
	appToken string
	entity   int
	entities []Entity
	cache    map[string]int
}

type Entity struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// Row is an entry as GLPI returns it.
type Row map[string]any

func (r Row) Str(k string) string {
	switch v := r[k].(type) {
	case string:
		return html.UnescapeString(v) // GLPI 10 stores & < > as entities
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		if v {
			return "1"
		}
	}
	return ""
}

func (r Row) Int(k string) int { n, _ := strconv.Atoi(r.Str(k)); return n }

// F are the fields of an entry to write.
type F = map[string]any

const maxAnswer = 256 << 20

func (c *Client) raw(ctx context.Context, method, path string, body any, head map[string]string) (int, http.Header, []byte, error) {
	var rd io.Reader
	kind := "application/json"
	if u, ok := body.(*upload); ok {
		rd, kind = bytes.NewReader(u.body), u.kind
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/"+path, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", kind)
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Session-Token", c.token)
	}
	if c.appToken != "" {
		req.Header.Set("App-Token", c.appToken)
	}
	for k, v := range head {
		req.Header.Set(k, v)
	}
	res, err := c.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address, which the caller names
		}
		return 0, nil, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	return res.StatusCode, res.Header, bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), err
}

func (c *Client) call(ctx context.Context, method, path string, body, out any, head map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	status, _, b, err := c.raw(ctx, method, path, body, head)
	if err != nil {
		return fmt.Errorf("%w: %w", errConnection, err)
	}
	if status >= 400 {
		var l []any
		e := &Error{Code: fmt.Sprintf("HTTP %d", status), Status: status}
		if json.Unmarshal(b, &l) == nil && len(l) > 0 {
			if s, ok := l[0].(string); ok {
				e.Code = s
			}
			if len(l) > 1 {
				if s, ok := l[1].(string); ok {
					e.Message = s
				} else {
					e.Message = messages(l[1])
				}
			}
		}
		return e
	}
	if status >= 300 {
		return &Error{Code: "with a redirect", Status: status}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return &Error{Code: "with something else than JSON", Status: status}
	}
	return nil
}

// messages collects the texts in GLPI's answer to a refused entry.
func messages(v any) string {
	switch x := v.(type) {
	case map[string]any:
		if s, ok := x["message"].(string); ok {
			return s
		}
	case []any:
		var l []string
		for _, y := range x {
			if s := messages(y); s != "" && !slices.Contains(l, s) {
				l = append(l, s)
			}
		}
		return strings.Join(l, " ")
	}
	return ""
}

// ---- finding the server ----

var (
	schemeRE = regexp.MustCompile(`(?i)^(https?)://(.*)$`)
	apiEndRE = regexp.MustCompile(`/(apirest\.php|api\.php)(/.*)?$`)
)

type candidate struct {
	root  string
	paths []string
}

// candidates lists where the API may be, HTTPS before HTTP.
func candidates(address string) []candidate {
	rest := strings.TrimRight(strings.TrimSpace(address), "/")
	schemes := []string{"https", "http"}
	if m := schemeRE.FindStringSubmatch(rest); m != nil {
		schemes, rest = []string{strings.ToLower(m[1])}, m[2]
	}
	rest = apiEndRE.ReplaceAllString(rest, "")
	host, path, _ := strings.Cut(rest, "/")
	if strings.Count(host, ":") > 1 && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	dirs := []string{"", "/glpi"}
	if path != "" {
		dirs = []string{"/" + path}
	}
	var out []candidate
	for _, s := range schemes {
		c := candidate{root: s + "://" + host}
		for _, d := range dirs {
			c.paths = append(c.paths, d+"/apirest.php", d+"/api.php/v1")
		}
		out = append(out, c)
	}
	return out
}

var errCA = errors.New("the CA certificate is not in PEM format, which starts with -----BEGIN CERTIFICATE-----")

// CheckCA reports whether text holds certificates that Login.CACert can use.
func CheckCA(text string) error {
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(text)) {
		return errCA
	}
	return nil
}

func transport(l *Login) (*http.Transport, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12}
	if l.CACert != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(l.CACert)) {
			return nil, errCA
		}
		t.RootCAs = pool
	}
	if l.Fingerprint != "" {
		// Exactly one certificate is accepted, whatever name or date it has.
		t.InsecureSkipVerify = true
		t.VerifyConnection = func(cs tls.ConnectionState) error {
			if fp := fingerprint(cs.PeerCertificates[0]); fp != l.Fingerprint {
				return &CertError{Host: cs.ServerName, Fingerprint: fp, Reason: "it is not the one that was accepted before"}
			}
			return nil
		}
	}
	// No proxy: credentials go to the server that was named, and nowhere else.
	return &http.Transport{Proxy: nil, TLSClientConfig: t, MaxIdleConnsPerHost: 8, IdleConnTimeout: 60 * time.Second,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, TLSHandshakeTimeout: 15 * time.Second}, nil
}

func fingerprint(c *x509.Certificate) string {
	h := sha256.Sum256(c.Raw)
	return hex.EncodeToString(h[:])
}

// certProblem turns a refused certificate into a CertError that carries its
// fingerprint, and returns nil for other errors.
func certProblem(host string, err error) error {
	var own *CertError
	if errors.As(err, &own) {
		return &CertError{Host: host, Fingerprint: own.Fingerprint, Reason: own.Reason}
	}
	var v *tls.CertificateVerificationError
	if errors.As(err, &v) && len(v.UnverifiedCertificates) > 0 {
		return &CertError{Host: host, Fingerprint: fingerprint(v.UnverifiedCertificates[0]), Reason: v.Err.Error()}
	}
	return nil
}

type movedError struct{ to string }

func (e *movedError) Error() string {
	return "this address leads on to " + e.to + ". If that is your GLPI server, enter it instead"
}

// probe returns the address of the API if one answers at base.
func (c *Client) probe(ctx context.Context, base string, hops int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p := &Client{base: base, http: c.http}
	status, head, b, err := p.raw(ctx, "GET", "initSession", nil, nil)
	if err != nil {
		return "", err
	}
	switch status {
	case 301, 302, 307, 308:
		from, _ := url.Parse(base + "/initSession")
		to, err := from.Parse(head.Get("Location"))
		if err != nil || hops == 0 {
			return "", nil
		}
		if !strings.EqualFold(to.Hostname(), from.Hostname()) { // the password only goes to the server that was named
			return "", &movedError{to.Scheme + "://" + to.Host}
		}
		to.RawQuery, to.Fragment = "", ""
		if next, ok := strings.CutSuffix(strings.TrimRight(to.String(), "/"), "/initSession"); ok {
			return c.probe(ctx, next, hops-1)
		}
		return "", nil
	}
	var l []any
	if json.Unmarshal(b, &l) == nil && len(l) > 0 {
		if s, ok := l[0].(string); ok && strings.HasPrefix(s, "ERROR") {
			return base, nil
		}
	}
	return "", nil
}

func (c *Client) locate(ctx context.Context, l *Login) error {
	var last error
	for _, cand := range candidates(l.Address) {
		for _, p := range cand.paths {
			base, err := c.probe(ctx, cand.root+p, 3)
			if err != nil {
				u, _ := url.Parse(cand.root)
				if u == nil {
					return errors.New("the address of the GLPI server is not valid")
				}
				if ce := certProblem(u.Hostname(), err); ce != nil {
					return ce // never fall back to HTTP after this
				}
				if me := (*movedError)(nil); errors.As(err, &me) {
					return me
				}
				if last == nil {
					last = err
				}
				break
			}
			if base == "" {
				continue
			}
			if strings.HasPrefix(base, "http://") && !l.AllowHTTP {
				return &PlainError{Base: base}
			}
			c.base = base
			return nil
		}
	}
	const check = `Check the address and that "Enable Legacy REST API" is on in GLPI, under Setup > General > API`
	if last != nil {
		return fmt.Errorf("no GLPI answered at %s (%w). %s", l.Address, last, check)
	}
	return fmt.Errorf("something answered at %s, but not GLPI's REST API. %s", l.Address, check)
}

// Open finds the server, signs in and selects the entity.
func Open(ctx context.Context, l Login) (*Client, error) {
	t, err := transport(&l)
	if err != nil {
		return nil, err
	}
	c := &Client{shown: strings.TrimSuffix(l.Link, "/"), cache: map[string]int{}, http: &http.Client{Transport: t,
		// Never forward credentials to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if err := c.locate(ctx, &l); err != nil {
		return nil, err
	}
	c.appToken = l.AppToken
	var in struct {
		Token string `json:"session_token"`
	}
	cred := base64.StdEncoding.EncodeToString([]byte(l.User + ":" + l.Password))
	if err := c.call(ctx, "GET", "initSession", nil, &in, map[string]string{"Authorization": "Basic " + cred}); err != nil {
		return nil, err
	}
	c.token = in.Token
	if err := c.pickEntity(ctx, l.Entity); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Close signs out.
func (c *Client) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.raw(ctx, "GET", "killSession", nil, nil)
	c.http.CloseIdleConnections()
}

func (c *Client) pickEntity(ctx context.Context, want int) error {
	var in struct {
		Mine json.RawMessage `json:"myentities"`
	}
	if err := c.call(ctx, "GET", "getMyEntities?is_recursive=true", nil, &in, nil); err != nil {
		return err
	}
	var l []Row
	if json.Unmarshal(in.Mine, &l) != nil {
		var m map[string]Row // PHP turns lists with gaps into objects
		if err := json.Unmarshal(in.Mine, &m); err != nil {
			return &Error{Code: "with an unknown list of entities"}
		}
		for _, r := range m {
			l = append(l, r)
		}
		slices.SortFunc(l, func(a, b Row) int { return cmp.Compare(a.Int("id"), b.Int("id")) })
	}
	for _, r := range l {
		c.entities = append(c.entities, Entity{ID: r.Int("id"), Name: r.Str("name")})
	}
	if len(c.entities) == 0 {
		return errors.New("this GLPI account has no access to any entity")
	}
	c.entity = c.entities[0].ID
	if want >= 0 {
		if !slices.ContainsFunc(c.entities, func(e Entity) bool { return e.ID == want }) {
			return errors.New("this GLPI account can't use the chosen entity. Choose another in the GLPI settings")
		}
		c.entity = want
	}
	return c.activate(ctx, c.entity)
}

// activate selects what is in view: one entity, or all of the account for allEntities.
func (c *Client) activate(ctx context.Context, entity int) error {
	b := F{"entities_id": entity, "is_recursive": false}
	if entity == allEntities {
		// GLPI means all when none is named. The word "all" from its documentation becomes
		// the number 0 there, which is the root entity alone.
		b = F{}
	}
	return c.call(ctx, "POST", "changeActiveEntities", b, nil, nil)
}

const allEntities = -1

// everywhere runs f with all entities of the account in view.
func (c *Client) everywhere(ctx context.Context, f func() error) error {
	if err := c.activate(ctx, allEntities); err != nil {
		return err
	}
	err := f()
	return errors.Join(err, c.activate(ctx, c.entity))
}

func (c *Client) Entities() []Entity { return c.entities }

// URL is the address of GLPI itself, for links and messages.
func (c *Client) URL() string {
	if c.shown != "" {
		return c.shown
	}
	return strings.TrimSuffix(strings.TrimSuffix(c.base, "/apirest.php"), "/api.php/v1")
}

// AppURL is the address that GLPI itself puts into its links and QR codes, from
// its settings. It is empty when GLPI doesn't say.
func (c *Client) AppURL(ctx context.Context) string {
	var in struct {
		Conf Row `json:"cfg_glpi"`
	}
	if c.call(ctx, "GET", "getGlpiConfig", nil, &in, nil) != nil {
		return ""
	}
	return strings.TrimSuffix(in.Conf.Str("url_base"), "/")
}

func (c *Client) link(page string, id int) string {
	return fmt.Sprintf("%s/front/%s.form.php?id=%d", c.URL(), page, id)
}

// ---- reading ----

func (c *Client) list(ctx context.Context, path string, search F) ([]Row, error) {
	q := url.Values{"range": {"0-9999"}}
	for k, v := range search {
		q.Set("searchText["+k+"]", fmt.Sprint(v))
	}
	var raw json.RawMessage
	if err := c.call(ctx, "GET", path+"?"+q.Encode(), nil, &raw, nil); err != nil {
		return nil, err
	}
	var l []Row
	json.Unmarshal(raw, &l) // an empty answer can be an object
	return l, nil
}

func same(a, b string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) }

// findAll returns the entries whose text column has exactly this value,
// except for case.
func (c *Client) findAll(ctx context.Context, itemtype, field, value string) ([]Row, error) {
	// GLPI searches for parts of a text, and some versions escape special
	// characters. So search for the longest plain part and compare here.
	seg := ""
	for _, s := range strings.FieldsFunc(value, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsSpace(r) && !strings.ContainsRune(".,()+/-", r)
	}) {
		if len([]rune(s)) > len([]rune(seg)) {
			seg = s
		}
	}
	if seg = strings.TrimSpace(seg); seg == "" {
		return nil, nil
	}
	l, err := c.list(ctx, itemtype, F{field: seg})
	return slices.DeleteFunc(l, func(r Row) bool { return !same(r.Str(field), value) }), err
}

func (c *Client) children(ctx context.Context, parent string, id int, itemtype string) ([]Row, error) {
	return c.list(ctx, fmt.Sprintf("%s/%d/%s", parent, id, itemtype), nil)
}

// ---- writing ----

func (c *Client) add(ctx context.Context, itemtype string, f F) (int, error) {
	var r Row
	if err := c.call(ctx, "POST", itemtype, F{"input": f}, &r, nil); err != nil {
		return 0, err
	}
	if r.Int("id") == 0 {
		return 0, &Error{Code: "without an id for the new entry"}
	}
	return r.Int("id"), nil
}

func (c *Client) update(ctx context.Context, itemtype string, id int, f F) error {
	f["id"] = id
	return c.call(ctx, "PUT", fmt.Sprintf("%s/%d", itemtype, id), F{"input": f}, nil, nil)
}

func (c *Client) remove(ctx context.Context, itemtype string, id int) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("%s/%d?force_purge=true", itemtype, id), nil, nil, nil)
}

// addMany adds entries in bulk. The ids line up with the rows, with 0 for a
// refused one, and problems holds each reason once.
func (c *Client) addMany(ctx context.Context, itemtype string, rows []F, progress func(done int)) (ids []int, problems []string, err error) {
	const size = 50
	for i := 0; i < len(rows); i += size {
		chunk := rows[i:min(i+size, len(rows))]
		got := make([]int, len(chunk))
		var raw []any
		err := c.call(ctx, "POST", itemtype, F{"input": chunk}, &raw, nil)
		if fatal(err) {
			return ids, problems, err
		}
		if err != nil {
			problems = appendNew(problems, err.Error())
		}
		// A partial failure is reported as ["ERROR_GLPI_PARTIAL_ADD", [...]]
		if len(raw) > 1 {
			if _, ok := raw[0].(string); ok {
				raw, _ = raw[1].([]any)
			}
		}
		for k, x := range raw {
			m, _ := x.(map[string]any)
			if k >= len(got) || m == nil {
				break
			}
			if got[k] = Row(m).Int("id"); got[k] == 0 {
				problems = appendNew(problems, (&Error{Code: "with a refusal", Message: Row(m).Str("message")}).Error())
			}
		}
		ids = append(ids, got...)
		if progress != nil {
			progress(len(ids))
		}
	}
	return ids, problems, nil
}

func appendNew(l []string, s string) []string {
	if s == "" || slices.Contains(l, s) {
		return l
	}
	return append(l, s)
}

// cut shortens a text to what GLPI's columns hold.
func cut(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 250 {
		s = strings.TrimSpace(string(r[:250]))
	}
	return s
}

// dropdown returns the id of an entry by its name and adds it if it is
// missing. It is 0 for an empty name.
func (c *Client) dropdown(ctx context.Context, itemtype, name string, extra F) (int, error) {
	return c.ensure(ctx, itemtype, "name", name, extra, nil)
}

// device is the same for a kind of component, with fields for a new one.
func (c *Client) device(ctx context.Context, itemtype, name string, fresh F) (int, error) {
	f := F{"entities_id": c.entity, "is_recursive": 1}
	for k, v := range fresh {
		f[k] = v
	}
	return c.ensure(ctx, itemtype, "designation", name, nil, f)
}

func (c *Client) ensure(ctx context.Context, itemtype, field, name string, match, fresh F) (int, error) {
	name = cut(name)
	if name == "" {
		return 0, nil
	}
	key := fmt.Sprint(itemtype, "\x00", strings.ToLower(name), "\x00", match)
	if id := c.cache[key]; id != 0 {
		return id, nil
	}
	hits, err := c.findAll(ctx, itemtype, field, name)
	if err != nil {
		return 0, err
	}
	for _, r := range hits {
		ok := true
		for k, v := range match {
			ok = ok && r.Str(k) == fmt.Sprint(v)
		}
		if ok {
			c.cache[key] = r.Int("id")
			return r.Int("id"), nil
		}
	}
	f := F{field: name}
	for _, m := range []F{match, fresh} {
		for k, v := range m {
			f[k] = v
		}
	}
	id, err := c.add(ctx, itemtype, f)
	if err == nil {
		c.cache[key] = id
	}
	return id, err
}

// Report follows a transfer to GLPI.
type Report struct {
	Step     func(text string, percent float64)
	Problems []string
}

func (r *Report) step(percent float64, format string, a ...any) {
	if r.Step != nil {
		r.Step(fmt.Sprintf(format, a...), percent)
	}
}

func (r *Report) problem(what string, err error) {
	r.Problems = appendNew(r.Problems, what+": "+err.Error())
}

// attempt notes a refused item and goes on, because one item must not lose
// the rest. Only a lost connection is returned.
func (r *Report) attempt(what string, err error) error {
	if err == nil || fatal(err) {
		return err
	}
	r.problem(what, err)
	return nil
}
