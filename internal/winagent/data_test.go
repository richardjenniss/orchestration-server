package winagent

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A script gets a file from the server and sends one back.
func TestScriptData(t *testing.T) {
	sent, refuse := "", false
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			http.Error(w, "unknown key", http.StatusForbidden)
			return
		}
		switch r.Method + r.URL.Path {
		case "GET/winagent/data/j1":
			io.WriteString(w, "settings")
		case "POST/winagent/result/j1":
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			b, _ := io.ReadAll(z)
			sent = string(b)
			if refuse {
				http.Error(w, "this can't be used", http.StatusBadRequest)
			}
		default:
			t.Error(r.Method, r.URL)
		}
	}))
	defer ts.Close()
	f := &fake{dir: t.TempDir()}
	f.do = func(context.Context, func(string), string, []string) int {
		env := map[string]string{}
		for _, e := range f.env {
			k, v, _ := strings.Cut(e, "=")
			env[k] = v
		}
		b, err := os.ReadFile(env["ORCH_DATA"])
		if err != nil {
			t.Error(err)
		}
		os.WriteFile(env["ORCH_RESULT"], append(b, " of "+env["ORCH_DIR"]...), 0o600)
		return 0
	}
	a := &Agent{cfg: proto.WinAgentConfig{Server: strings.TrimPrefix(ts.URL, "https://"), Token: "token"}, http: ts.Client()}
	run := func() proto.WinJobStatus {
		r := newJobRunner(t.TempDir(), powerFake{f})
		r.input, r.output = a.jobInput, a.jobOutput
		if err := r.start(proto.WinJob{ID: "j1", Kind: proto.WinCommand, Input: true, Output: true, Minutes: 1}); err != nil {
			t.Fatal(err)
		}
		return wait(t, r)
	}
	if s := run(); s.State != proto.JobPassed || sent != "settings of "+f.dir {
		t.Error(s, sent)
	}
	refuse = true
	if s := run(); s.State != proto.JobFailed || !strings.Contains(s.Error, "this can't be used") {
		t.Error(s)
	}
	if l, _ := filepath.Glob(filepath.Join(f.dir, "*")); len(l) != 0 {
		t.Error("files stay behind:", l)
	}
}
