// Package svc has the parts of a service in a container on the server that do
// not need the rest of the server: what runs inside of the container, the
// certificates, the way to the package servers, and the LDAP directory.
package svc

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Proxy lets containers load packages over the server's own way to the internet.
// So a deployment also works when the client network has no router. It serves
// only the hosts that a running deployment needs, and asks them over HTTPS. A
// mirror without HTTPS is asked over HTTP: the packages are signed, so nobody on
// the way can change them.
type Proxy struct {
	mu    sync.Mutex
	allow map[string]map[string]int // by address of the container, then by host
	rt    http.RoundTripper
}

func NewProxy() *Proxy {
	return &Proxy{allow: map[string]map[string]int{}, rt: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 60 * time.Second, MaxIdleConnsPerHost: 4}}
}

// Allow opens the way for a container until the result is called.
func (p *Proxy) Allow(address string, hosts ...string) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.allow[address]
	if m == nil {
		m = map[string]int{}
		p.allow[address] = m
	}
	for _, h := range hosts {
		m[h]++
	}
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, h := range hosts {
			if m[h]--; m[h] <= 0 {
				delete(m, h)
			}
		}
	})
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	from, _, _ := net.SplitHostPort(r.RemoteAddr)
	host := strings.ToLower(r.URL.Hostname())
	p.mu.Lock()
	ok := p.allow[from][host] > 0
	p.mu.Unlock()
	if !ok || r.URL.Scheme != "http" || r.URL.Port() != "" && r.URL.Port() != "80" || r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "this address can't be reached from here", http.StatusForbidden)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI, out.Host = "", r.URL.Host
	for _, h := range []string{"Proxy-Connection", "Proxy-Authorization", "Connection", "Te", "Upgrade"} {
		out.Header.Del(h)
	}
	u := *r.URL
	u.Scheme, u.Host = "https", host
	out.URL = &u
	res, err := p.rt.RoundTrip(out)
	if err != nil && r.Context().Err() == nil {
		out.URL = r.URL
		res, err = p.rt.RoundTrip(out)
	}
	if err != nil {
		http.Error(w, "the server can't reach "+host, http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	for k, v := range res.Header {
		if k != "Connection" && k != "Keep-Alive" {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(res.StatusCode)
	io.Copy(w, res.Body)
}
