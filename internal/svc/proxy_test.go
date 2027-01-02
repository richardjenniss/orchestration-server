package svc

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type trip func(*http.Request) (*http.Response, error)

func (f trip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProxy(t *testing.T) {
	p := NewProxy()
	var asked []string
	noTLS := false
	p.rt = trip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.String())
		if noTLS && r.URL.Scheme == "https" {
			return nil, errors.New("no HTTPS")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("list"))}, nil
	})
	get := func(method, from, url string) int {
		r := httptest.NewRequest(method, url, nil)
		r.RemoteAddr = from + ":5000"
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code
	}
	const u = "http://deb.debian.org/debian/x"
	if get("GET", "10.77.0.20", u) != 403 {
		t.Error("open without a deployment")
	}
	end := p.Allow("10.77.0.20", "deb.debian.org")
	if get("GET", "10.77.0.20", u) != 200 || strings.Join(asked, " ") != "https://deb.debian.org/debian/x" {
		t.Error(asked)
	}
	noTLS, asked = true, nil
	if get("GET", "10.77.0.20", u) != 200 || len(asked) != 2 || asked[1] != u {
		t.Error(asked)
	}
	for _, x := range [][3]string{{"GET", "10.77.0.21", u}, {"POST", "10.77.0.20", u}, {"GET", "10.77.0.20", "http://10.77.0.1/"}, {"GET", "10.77.0.20", "http://deb.debian.org:22/"}} {
		if get(x[0], x[1], x[2]) != 403 {
			t.Errorf("%v was let through", x)
		}
	}
	end()
	if get("GET", "10.77.0.20", u) != 403 {
		t.Error("still open after the deployment")
	}
}
