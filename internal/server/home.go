package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/svc"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Home Assistant, from the official image of its makers. This server downloads the
// image itself and data/home.sh runs it without Docker. Its people come from the
// LDAP server through orch-signin, and data/home/__init__.py keeps their rights up
// to date.

var (
	homeProfiles = []string{"Read only", "User", "Administrator"}
	homeRights   = []groupRight{{svc.ReadOnly, "Read only"}, {svc.Users, "User"}, {"technicians", "User"}, {svc.Administrators, "Administrator"}}
)

type homeService struct {
	// Release is the version to get, such as 2026.12.4, or empty for the newest.
	Release string       `json:"release"`
	Rights  []groupRight `json:"rights"`
}

// homeTested is the version that this server was tested with.
const homeTested = "2026.12.4"

var homeReleaseRE = regexp.MustCompile(`^20[0-9]{2}\.[0-9]{1,2}\.[0-9]{1,2}$`)

func (h *homeService) check() error {
	if h == nil {
		return errors.New("the settings of Home Assistant are missing")
	}
	if h.Release = strings.TrimSpace(h.Release); h.Release != "" && (!homeReleaseRE.MatchString(h.Release) || newerVersion(homeTested, h.Release)) {
		return fmt.Errorf("the version looks like %s, and can't be older than that", homeTested)
	}
	return nil
}

// ---- the image ----

// registry is a place with images for containers.
type registry struct{ auth, service, host, repo string }

// Both have the very same image.
var homeRegistries = []registry{
	{"https://ghcr.io/token", "ghcr.io", "https://ghcr.io", "home-assistant/home-assistant"},
	{"https://auth.docker.io/token", "registry.docker.io", "https://registry-1.docker.io", "homeassistant/home-assistant"},
}

type imagePart struct {
	Type     string `json:"mediaType"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
	Platform struct {
		Arch string `json:"architecture"`
		OS   string `json:"os"`
	} `json:"platform"`
}

type homeImage struct {
	from    registry
	token   string
	Version string
	Layers  []imagePart
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (g registry) get(ctx context.Context, url, token, accept string) (_ *http.Response, err error) {
	rec := trace.Begin(ctx, "GET "+url)
	defer func() { rec.End(err) }()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "orchestration-server")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	a, err := downloadClient.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the site %s can't be reached. This server needs the internet for this, through the router under Network or a second adapter (%w)", siteName(r.URL.Host), err)
	}
	if a.StatusCode != http.StatusOK {
		a.Body.Close()
		if a.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%s does not have it: %w", siteName(r.URL.Host), errNotThere)
		}
		return nil, fmt.Errorf("%s answered %s", siteName(r.URL.Host), a.Status)
	}
	return a, nil
}

// read gets a small document. With a digest it has to be exactly that one.
func (g registry) read(ctx context.Context, path, digest, token, accept string, out any) error {
	a, err := g.get(ctx, path, token, accept)
	if err != nil {
		return err
	}
	defer a.Body.Close()
	var body io.Reader = io.LimitReader(a.Body, 8<<20)
	var sum *sumReader
	if digest != "" {
		sum = newSumReader(body, strings.TrimPrefix(digest, "sha256:"))
		body = sum
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if sum != nil {
		if err := sum.check(); err != nil {
			return err
		}
	}
	return json.Unmarshal(b, out)
}

// find reads what an image consists of, for a PC.
func (g registry) find(ctx context.Context, tag string) (*homeImage, error) {
	const (
		lists = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json"
		ones  = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
	)
	var t struct{ Token string }
	if err := g.read(ctx, g.auth+"?service="+g.service+"&scope=repository:"+g.repo+":pull", "", "", "", &t); err != nil {
		return nil, err
	}
	at := g.host + "/v2/" + g.repo
	var x struct {
		Manifests []imagePart `json:"manifests"`
		Config    imagePart   `json:"config"`
		Layers    []imagePart `json:"layers"`
	}
	if err := g.read(ctx, at+"/manifests/"+tag, "", t.Token, lists+", "+ones, &x); err != nil {
		return nil, err
	}
	if len(x.Manifests) > 0 {
		i := slices.IndexFunc(x.Manifests, func(p imagePart) bool { return p.Platform.OS == "linux" && p.Platform.Arch == "amd64" })
		if i < 0 || !digestRE.MatchString(x.Manifests[i].Digest) {
			return nil, errors.New("there is no image of Home Assistant for this kind of computer")
		}
		d := x.Manifests[i].Digest
		if err := g.read(ctx, at+"/manifests/"+d, d, t.Token, ones, &x); err != nil {
			return nil, err
		}
	}
	if len(x.Layers) == 0 || len(x.Layers) > 200 || !digestRE.MatchString(x.Config.Digest) || slices.ContainsFunc(x.Layers, func(p imagePart) bool { return !digestRE.MatchString(p.Digest) }) {
		return nil, errors.New("the description of the image of Home Assistant can't be read")
	}
	var c struct {
		Config struct{ Labels map[string]string } `json:"config"`
	}
	if err := g.read(ctx, at+"/blobs/"+x.Config.Digest, x.Config.Digest, t.Token, "", &c); err != nil {
		return nil, err
	}
	out := &homeImage{g, t.Token, cmp.Or(c.Config.Labels["io.hass.version"], c.Config.Labels["org.opencontainers.image.version"]), x.Layers}
	if out.Version == "" || len(out.Version) > 30 {
		return nil, errors.New("the image of Home Assistant does not tell its version")
	}
	return out, nil
}

// homeImages finds a version in all places that have it.
func homeImages(ctx context.Context, release string) ([]*homeImage, error) {
	var l []*homeImage
	var errs error
	for _, g := range homeRegistries {
		x, err := g.find(ctx, cmp.Or(release, "stable"))
		if err == nil {
			l = append(l, x)
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else if errs == nil || errors.Is(errs, errNotThere) {
			errs = err
		}
	}
	if len(l) == 0 {
		if errors.Is(errs, errNotThere) {
			return nil, fmt.Errorf("there is no version %s of Home Assistant", cmp.Or(release, "stable"))
		}
		return nil, errs
	}
	return l, nil
}

// putHome brings the image into the container. Nothing of it stays on this server.
func (s *Server) putHome(ctx context.Context, st *State, v *Service, l []*homeImage, t *work) error {
	if err := s.inService(ctx, v, svc.Vars{"PROXY": s.proxyURL(st)}, "home-begin"); err != nil {
		return err
	}
	var total, before int64
	for _, p := range l[0].Layers {
		total += p.Size
	}
	from := 0 // in l, the place that works
	for i, p := range l[0].Layers {
		for {
			g := l[from]
			if !slices.ContainsFunc(g.Layers, func(x imagePart) bool { return x.Digest == p.Digest }) {
				return errors.New("the download broke off")
			}
			err := s.putLayer(ctx, v, g, p, func(r io.Reader) io.Reader {
				return &followed{r: r, t: t, what: "Downloading Home Assistant " + g.Version, n: before, total: total}
			})
			if err == nil {
				break
			}
			if from++; ctx.Err() != nil || from == len(l) {
				return err
			}
		}
		before += p.Size
		if err := s.inService(ctx, v, svc.Vars{"WHAT": fmt.Sprintf("Unpacking part %d of %d", i+1, len(l[0].Layers))}, "home-layer"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) putLayer(ctx context.Context, v *Service, g *homeImage, p imagePart, follow func(io.Reader) io.Reader) error {
	a, err := g.from.get(ctx, g.from.host+"/v2/"+g.from.repo+"/blobs/"+p.Digest, g.token, "")
	if err != nil {
		return err
	}
	defer a.Body.Close()
	sum := newSumReader(follow(io.LimitReader(a.Body, p.Size+1)), strings.TrimPrefix(p.Digest, "sha256:"))
	if err := s.sendFile(ctx, v, "/var/lib/home-assistant/layer", sum); err != nil {
		return err
	}
	return sum.check()
}

// newHome gets and installs the version that the settings ask for. It tells false when
// that is there already.
func (s *Server) newHome(ctx context.Context, id string, do func(string, func(context.Context, *work) error) error) (bool, error) {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return false, errNoService
	}
	version := ""
	if err := do(doHome, func(ctx context.Context, t *work) error {
		l, err := homeImages(ctx, v.Home.Release)
		if err != nil {
			return err
		}
		if v.Version != "" && !newerVersion(l[0].Version, v.Version) {
			t.note("Home Assistant " + v.Version + " is the newest version.")
			return nil
		}
		version = l[0].Version
		return s.putHome(ctx, st, v, l, t)
	}); err != nil || version == "" {
		return false, err
	}
	return true, do(doProgram, func(ctx context.Context, t *work) error { return s.installHome(ctx, st, v, version) })
}

// installHome sets up what is there, or the image that putHome brought before.
func (s *Server) installHome(ctx context.Context, st *State, v *Service, version string) error {
	vars := svc.Vars{"NAME": st.fqdn(v), "VERSION": version, "SIGNIN": ""}
	if version != "" {
		var err error
		if vars["SIGNIN"], err = s.putSignIn(ctx, v); err != nil {
			return err
		}
	}
	return s.inService(ctx, v, vars, "home")
}

// ---- settings ----

func (s *State) homeSetup(v *Service) (svc.Vars, error) {
	in := svc.HomeFiles()
	in["LDAP"] = ""
	if s.ldap() != nil {
		in["LDAP"] = "1"
	}
	var err, perr error
	in["PEOPLE"], err = s.signInFile(v)
	in["INPUT"], perr = s.homeInput(v, nil)
	return in, errors.Join(err, perr)
}

func (s *State) homeInput(v *Service, l *mqttLogin) (string, error) {
	pw, err := s.unseal(v.App.Password)
	if err != nil {
		return "", err
	}
	in := m{"user": v.App.User, "password": pw, "zone": s.zone().String(), "url": "https://" + s.fqdn(v)}
	if l != nil {
		in["mqttHost"], in["mqttPort"], in["mqttUser"], in["mqttPassword"] = l.Host, 8883, l.User, l.Password
	}
	b, err := json.Marshal(in)
	return string(b), err
}

// pingHome opens the page and signs in with the local login.
func (s *Server) pingHome(ctx context.Context, st *State, v *Service) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	in, err := st.homeInput(v, nil)
	if err != nil {
		return err
	}
	return cmp.Or(st.webPage(ctx, v, "/", "Home Assistant"), s.inService(ctx, v, svc.Vars{"INPUT": in, "ACTION": "try"}, "home-talk", "home-try"))
}

func (s *Server) connectHome(ctx context.Context, st *State, v *Service, l *mqttLogin) error {
	in, err := st.homeInput(v, l)
	if err != nil {
		return err
	}
	return s.inService(ctx, v, svc.Vars{"INPUT": in, "ACTION": "mqtt"}, "home-talk", "home-try")
}
