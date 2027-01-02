package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// The wiki, a MediaWiki from the packages of Debian. data/wiki.sh installs it. Its
// extension in data/wiki signs people in through the LDAP server.

// wikiCopyFile is where copy.php leaves the readable copy in the container.
const wikiCopyFile = "/var/lib/orchestration-wiki/copy.zip"

// wikiURL is the address of the wiki for other services, or empty.
func (s *State) wikiURL() string {
	if v := s.ready(svcWiki); v != nil {
		return "https://" + s.fqdn(v)
	}
	return ""
}

// glpiURL is the address where people open GLPI, whoever set it up.
func (s *State) glpiURL() string {
	if s.GLPI == nil {
		return ""
	}
	if s.GLPI.URL != "" {
		return s.GLPI.URL
	}
	return s.GLPI.Address
}

// wikiConfig is what LocalSettings.php reads, without the password in it.
func (s *State) wikiConfig(v *Service) m {
	c := m{"title": v.Wiki.Title, "url": "https://" + s.fqdn(v), "open": v.Wiki.Open}
	if l := s.ldap(); l != nil {
		c["ldap"] = m{"uri": "ldaps://" + s.fqdn(l) + ":636", "base": l.LDAP.Base, "user": (&svc.Directory{Base: l.LDAP.Base}).Service(v.Kind), "rights": v.Wiki.Rights}
	}
	return c
}

// wikiLinks are for the start page.
func (s *State) wikiLinks(v *Service) []m {
	l := []m{{"name": "Orchestration Server", "url": "https://" + s.Settings.IP(), "about": "clients, virtual machines and everything on this server"}}
	if u := s.glpiURL(); u != "" {
		l = append(l, m{"name": "GLPI", "url": u, "about": "inventory and help desk, to report a problem or ask for something"})
	}
	if w := s.wazuh(); w != nil {
		l = append(l, m{"name": "Wazuh", "url": "https://" + s.fqdn(w), "about": "security of the machines, for administrators"})
	}
	if z := s.zabbix(); z != nil {
		l = append(l, m{"name": "Zabbix", "url": "https://" + s.fqdn(z), "about": "measurements of devices and sensors, with their history"})
	}
	return l
}

// wikiSetup are the variables of wiki-setup.sh.
func (s *State) wikiSetup(v *Service) (svc.Vars, error) {
	c := s.wikiConfig(v)
	if l, ok := c["ldap"].(m); ok {
		pw, err := s.unseal(v.Bind)
		if err != nil {
			return nil, err
		}
		l["password"] = pw
	}
	pw, err := s.unseal(v.App.Password)
	if err != nil {
		return nil, err
	}
	conf, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	in, err := json.Marshal(m{"first": v.State == svcDeploying, "password": pw, "links": s.wikiLinks(v), "glpi": s.glpiURL()})
	return svc.Vars{"CONFIG": string(conf), "INPUT": string(in)}, err
}

// wikiClient speaks to the API of the wiki. It goes to the address, so that it
// also works when this server asks another DNS server.
type wikiClient struct {
	http *http.Client
	url  string
}

func (s *State) wikiClient(v *Service) *wikiClient {
	pool := x509.NewCertPool()
	if v.OwnCert {
		pool, _ = x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM([]byte(v.Cert))
	} else if s.ServiceCA != nil {
		pool.AppendCertsFromPEM([]byte(s.ServiceCA.Cert))
	}
	jar, _ := cookiejar.New(nil)
	t := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: s.fqdn(v), MinVersion: tls.VersionTLS12}, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, net.JoinHostPort(v.Address, "443"))
		}}
	return &wikiClient{&http.Client{Transport: t, Jar: jar, Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, "https://" + s.fqdn(v)}
}

func (c *wikiClient) call(ctx context.Context, out any, kv ...string) error {
	f := url.Values{"format": {"json"}, "formatversion": {"2"}}
	for i := 0; i+1 < len(kv); i += 2 {
		f.Set(kv[i], kv[i+1])
	}
	r, err := http.NewRequestWithContext(ctx, "POST", c.url+"/w/api.php", nil)
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body := f.Encode()
	r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
	a, err := c.http.Do(r)
	if err != nil {
		return err
	}
	defer a.Body.Close()
	b, err := io.ReadAll(io.LimitReader(a.Body, 4<<20))
	if err != nil {
		return err
	}
	var e struct {
		Error *wikiError `json:"error"`
	}
	if a.StatusCode != 200 || json.Unmarshal(b, &e) != nil {
		return fmt.Errorf("the wiki answers with %s", a.Status)
	}
	if e.Error != nil {
		return e.Error
	}
	return json.Unmarshal(b, out)
}

type wikiError struct {
	Code string `json:"code"`
	Info string `json:"info"`
}

func (e *wikiError) Error() string { return "the wiki refuses it: " + e.Info }

// pingWiki tells whether the wiki with its database answers.
func (s *State) pingWiki(ctx context.Context, v *Service) error {
	var out struct{}
	err := s.wikiClient(v).call(ctx, &out, "action", "query", "meta", "siteinfo")
	if e := (*wikiError)(nil); errors.As(err, &e) && e.Code == "readapidenied" {
		return nil // as it should be without a sign-in
	}
	return err
}

func (c *wikiClient) token(ctx context.Context, kind string) (string, error) {
	var out struct {
		Query struct {
			Tokens map[string]string `json:"tokens"`
		} `json:"query"`
	}
	err := c.call(ctx, &out, "action", "query", "meta", "tokens", "type", kind)
	t := out.Query.Tokens[kind+"token"]
	if err == nil && t == "" {
		err = errors.New("the wiki gives no token")
	}
	return t, err
}

func (c *wikiClient) signIn(ctx context.Context, user, password string) error {
	t, err := c.token(ctx, "login")
	if err != nil {
		return err
	}
	var out struct {
		Login struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"clientlogin"`
	}
	if err := c.call(ctx, &out, "action", "clientlogin", "loginreturnurl", c.url+"/", "logintoken", t, "username", user, "password", password); err != nil {
		return err
	}
	if out.Login.Status != "PASS" {
		return errors.New("the wiki refuses the sign-in: " + out.Login.Message)
	}
	return nil
}

// tryWiki signs in with the saved local login, writes a page and deletes it again.
func (s *Server) tryWiki(ctx context.Context, id string) error {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	pw, err := st.unseal(v.App.Password)
	if err != nil {
		return err
	}
	c := st.wikiClient(v)
	if err := c.signIn(ctx, v.App.User, pw); err != nil {
		return err
	}
	t, err := c.token(ctx, "csrf")
	if err != nil {
		return err
	}
	var edit struct {
		Edit struct {
			Result string `json:"result"`
		} `json:"edit"`
	}
	const page = "Project:Test of the deployment"
	if err := c.call(ctx, &edit, "action", "edit", "title", page, "text", "This page is deleted again right away.", "token", t); err != nil {
		return fmt.Errorf("a test page could not be written: %w", err)
	}
	if edit.Edit.Result != "Success" {
		return errors.New("a test page could not be written")
	}
	var del struct{}
	if err := c.call(ctx, &del, "action", "delete", "title", page, "reason", "Test", "token", t); err != nil {
		return fmt.Errorf("the test page could not be deleted again: %w", err)
	}
	return nil
}

// ---- the readable copy ----

// copyWiki writes all pages as plain web pages into one file in the container,
// where it stays until the next one. sendWikiCopy hands it out.
func (s *Server) copyWiki(from context.Context, v *Service) (string, error) {
	if v.Kind != svcWiki {
		return "", errors.New("only the wiki has a readable copy")
	}
	if v.State != svcReady || !s.svc.running(v.ID) {
		return "", errors.New("start the service first")
	}
	return s.serviceTask(from, v.ID, "Make a readable copy of "+v.name(), true, func(ctx context.Context, t *work) error {
		if err := s.inService(ctx, v, nil, "wiki-copy"); err != nil {
			return err
		}
		return s.store.Update(func(st *State) error {
			if x := st.service(v.ID); x != nil && x.Wiki != nil {
				w := *x.Wiki
				w.Copied = time.Now()
				x.Wiki = &w
			}
			return nil
		})
	})
}

func (s *Server) sendWikiCopy(w http.ResponseWriter, r *http.Request, v *Service) {
	h, err := s.svc.containers()
	if err == nil && (v.Wiki == nil || v.Wiki.Copied.IsZero()) {
		err = errors.New("there is no readable copy yet")
	}
	if err == nil && !h.Running(v.ID) {
		err = errors.New("start the service first")
	}
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	s.events.add(r.Context(), 0, "Readable copy of "+v.name()+" downloaded", nil)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.zip"`, v.Host, v.Wiki.Copied.In(s.store.Get().zone()).Format("2006-01-02")))
	if err := h.Get(r.Context(), v.ID, wikiCopyFile, w); err != nil {
		panic(http.ErrAbortHandler) // so that the browser does not take half of it for all
	}
}
