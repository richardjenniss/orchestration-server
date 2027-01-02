package server

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// serviceSystem is the Linux that a service starts from. Services share it.
type serviceSystem struct {
	Name     string
	Template string // name of the container template
	Image    string // in the list of linuxcontainers.org
	Mirrors  []string
}

var (
	debian = serviceSystem{"Debian 13", "Debian 13 for server services", "debian:trixie:amd64:default", []string{"deb.debian.org", "security.debian.org"}}
	ubuntu = serviceSystem{"Ubuntu 24.04", "Ubuntu 24.04 for server services", "ubuntu:noble:amd64:default", []string{"archive.ubuntu.com", "security.ubuntu.com"}}
)

// The release of GLPI that is used when GitHub's list can't be read.
var knownGLPI = glpiRelease{Version: "12.0.3", Size: 0,
	URL: "https://github.com/glpi-project/glpi/releases/download/12.0.3/glpi-12.0.3.tgz",
	Sum: "7be43a9b472db86506975ccef278e8f1f8164c556b399e057184dae9fdedce02"}

const glpiRepo = "glpi-project/glpi"

type glpiRelease struct {
	Version, URL, Sum string
	Size              int64
}

// firstPerson is the account in a new directory with which an administrator
// signs in from then on. It is kept until the deployment is over.
type firstPerson struct {
	svc.Person
	Password []byte `json:"password,omitempty"`
}

// fileRef is a file on a storage.
type fileRef struct {
	Storage string `json:"storage"`
	File    string `json:"file"`
}

const (
	doNetwork   = "Prepare the network of this server for containers"
	doGLPI      = "Get GLPI"
	doContainer = "Make and start the container"
	doUpdates   = "Set the address and install the updates of the system"
	doProgram   = "Install the program"
	doHarden    = "Apply the CIS Level 1 rules"
	doSeal      = "Record the files for the integrity check"
	doRestart   = "Restart the container as a test"
	doPerson    = "Add your account and test the sign-in"
	doTry       = "Test GLPI and fill in the GLPI page"
	doTryWazuh  = "Test the sign-in to Wazuh"
	doAgents    = "Get the Wazuh agents for Windows and Linux"
	doTryFlow   = "Test the sign-in and the collector"
	doTryZabbix = "Test the sign-in and store a test value"
	doTryWiki   = "Test the sign-in and write a test page"
	doTryMQTT   = "Send a test message"
	doHome      = "Get Home Assistant"
	doTryHome   = "Test the sign-in to Home Assistant"
	doTrySyslog = "Send a test message to the log"
	doMove      = "Let the container take over, and test it"
	doTryNode   = "Test the sign-in to Node-RED"
)

func partStep(key string) string {
	return serviceParts[slices.IndexFunc(serviceParts, func(p struct{ key, what string }) bool { return p.key == key })].what
}

// deployService runs the whole deployment of a service that is saved already.
func (s *Server) deployService(from context.Context, id string) (string, error) {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return "", errNoService
	}
	return s.serviceTask(from, id, "Deploy "+v.name(), true, func(ctx context.Context, t *work) error {
		steps := []string{doNetwork, "Get " + v.kind().System.Name}
		if v.Kind == svcGLPI {
			steps = append(steps, doGLPI)
		}
		steps = append(steps, doContainer, doUpdates, partStep("zone"), partStep("access"), partStep("cert"), doProgram)
		if v.Kind == svcHome {
			steps = slices.Insert(steps, len(steps)-1, doHome)
		}
		if v.Kind == svcWazuh {
			steps = append(steps, doAgents)
		}
		steps = append(steps, doHarden)
		if v.Kind != svcLDAP && !v.boots() && st.ldap() != nil {
			steps = append(steps, partStep("ldap"))
		}
		if v.Kind != svcLDAP {
			steps = append(steps, partStep("app"))
		}
		if st.logClient(v) != nil {
			steps = append(steps, partStep("syslog"))
		}
		steps = append(steps, doSeal, doRestart)
		steps = append(steps, map[string]string{svcLDAP: doPerson, svcGLPI: doTry, svcWiki: doTryWiki, svcFlow: doTryFlow, svcZabbix: doTryZabbix, svcWazuh: doTryWazuh, svcMQTT: doTryMQTT, svcSyslog: doTrySyslog, svcNodeRED: doTryNode, svcHome: doTryHome, svcDHCP: doMove, svcDNS: doMove, svcTFTP: doMove}[v.Kind])
		t.plan(steps...)
		err := s.deploySteps(ctx, id)
		if err != nil {
			if h, herr := s.svc.containers(); herr == nil && h.Running(id) {
				h.Stop(context.WithoutCancel(ctx), id, true)
			}
			s.releaseFor(id)
		}
		if uerr := s.store.Update(func(st *State) error {
			v := st.service(id)
			if v == nil {
				return errNoService
			}
			if err != nil {
				v.State, v.Error, v.On = svcFailed, err.Error(), false
				if ctx.Err() != nil {
					v.Error = "the deployment was stopped"
				}
				return nil
			}
			v.State, v.Error, v.First, v.Archive = svcReady, "", nil, nil
			if v.Kind == svcLDAP {
				st.LDAPSignIn = true
			}
			return nil
		}); err == nil {
			err = uerr
		}
		s.changed()
		return err
	})
}

func (s *Server) deploySteps(ctx context.Context, id string) error {
	do := func(what string, f func(ctx context.Context, t *work) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		ctx, t := s.events.begin(ctx, 0, what)
		err := f(ctx, t)
		t.end(err)
		return err
	}
	part := func(key string) error { return cmp.Or(ctx.Err(), s.applyPart(ctx, id, key)) }

	if err := do(doNetwork, func(ctx context.Context, t *work) error {
		if err := s.bridgeNetwork(ctx); err != nil {
			return err
		}
		if v := s.store.Get().service(id); v != nil {
			return s.addressFree(ctx, v.Address, v.MAC)
		}
		return errNoService
	}); err != nil {
		return err
	}
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	if err := do("Get "+v.kind().System.Name, func(ctx context.Context, t *work) error { return s.serviceTemplate(ctx, id, t) }); err != nil {
		return err
	}
	st = s.store.Get()
	if v = st.service(id); v == nil {
		return errNoService
	}
	defer s.packages(st, v)()

	var archive *os.File
	if v.Kind == svcGLPI {
		if err := do(doGLPI, func(ctx context.Context, t *work) (err error) {
			archive, _, err = s.fetchGLPI(ctx, v.Archive, "", t)
			return err
		}); err != nil {
			return err
		}
		defer os.Remove(archive.Name())
		defer archive.Close()
	}
	if v.Kind == svcFlow || v.Kind == svcNodeRED {
		f, err := s.builtIn(v.Kind)
		if err != nil {
			return err
		}
		archive = f
		defer archive.Close()
	}
	if err := do(doContainer, func(ctx context.Context, t *work) error {
		// What an earlier try left is not worth to go on with.
		if err := s.dropDisk(v); err != nil {
			return err
		}
		return s.startService(ctx, id)
	}); err != nil {
		return err
	}
	if err := do(doUpdates, func(ctx context.Context, t *work) error { return s.inService(ctx, v, s.netVars(st, v), "prepare") }); err != nil {
		return err
	}
	if err := s.markPart(id, "net", st.wanted(v)["net"]); err != nil {
		return err
	}
	for _, key := range []string{"zone", "access", "cert"} {
		if err := part(key); err != nil {
			return err
		}
	}
	if v.Kind == svcHome {
		if _, err := s.newHome(ctx, id, do); err != nil {
			return err
		}
	} else if err := do(doProgram, func(ctx context.Context, t *work) error { return s.installProgram(ctx, st, v, archive) }); err != nil {
		return err
	}
	if v.Kind == svcWazuh {
		if err := do(doAgents, func(ctx context.Context, t *work) error { return s.fetchWazuhAgents(ctx, id, t) }); err != nil {
			return err
		}
	}
	if err := do(doHarden, func(ctx context.Context, t *work) error {
		return s.inService(ctx, v, svc.Vars{"KEEP": v.kind().Keep, "CLOSED": v.closed(), "USER": v.Linux.User, "PROXY": s.proxyURL(st)}, "harden")
	}); err != nil {
		return err
	}
	if v.Kind != svcLDAP && !v.boots() && s.store.Get().ldap() != nil {
		if err := part("ldap"); err != nil {
			return err
		}
	}
	if v.Kind != svcLDAP {
		if err := part("zone"); err != nil { // for PHP, which was not there before
			return err
		}
	}
	if v.Kind != svcLDAP {
		if err := part("app"); err != nil {
			return err
		}
	}
	if st := s.store.Get(); st.logClient(v) != nil && s.svc.running(st.syslog().ID) {
		if err := part("syslog"); err != nil {
			return err
		}
	}
	if err := do(doSeal, func(ctx context.Context, t *work) error {
		return s.inService(ctx, v, svc.Vars{"PROXY": s.proxyURL(st)}, "seal")
	}); err != nil {
		return err
	}
	if err := do(doRestart, func(ctx context.Context, t *work) error {
		if err := s.stopService(ctx, id); err != nil {
			return err
		}
		if err := s.startService(ctx, id); err != nil {
			return err
		}
		return s.answers(ctx, id)
	}); err != nil {
		return err
	}
	switch v.Kind {
	case svcDHCP, svcDNS, svcTFTP:
		return do(doMove, func(ctx context.Context, t *work) error { return s.moveOut(ctx, v) })
	case svcLDAP:
		return do(doPerson, func(ctx context.Context, t *work) error { return s.addFirst(id) })
	case svcWazuh:
		return do(doTryWazuh, func(ctx context.Context, t *work) error { return s.ping(ctx, id) })
	case svcFlow:
		return do(doTryFlow, func(ctx context.Context, t *work) error { return s.ping(ctx, id) })
	case svcMQTT:
		return do(doTryMQTT, func(ctx context.Context, t *work) error { return s.ping(ctx, id) })
	case svcSyslog:
		return do(doTrySyslog, func(ctx context.Context, t *work) error { return s.ping(ctx, id) })
	case svcHome:
		return do(doTryHome, func(ctx context.Context, t *work) error { return s.ping(ctx, id) })
	case svcNodeRED:
		return do(doTryNode, func(ctx context.Context, t *work) error { return s.ping(ctx, id) })
	case svcZabbix:
		return do(doTryZabbix, func(ctx context.Context, t *work) error { return s.tryZabbix(ctx, id) })
	case svcWiki:
		return do(doTryWiki, func(ctx context.Context, t *work) error { return s.tryWiki(ctx, id) })
	}
	return do(doTry, func(ctx context.Context, t *work) error { return s.fillGLPI(ctx, id, true) })
}

func (s *Server) markPart(id, key, sum string) error {
	return s.store.Update(func(st *State) error {
		v := st.service(id)
		if v == nil {
			return errNoService
		}
		m := map[string]string{}
		for k, x := range v.Applied {
			m[k] = x
		}
		m[key] = sum
		v.Applied = m
		return nil
	})
}

// bridgeNetwork puts the server's address on a bridge, once and for all.
func (s *Server) bridgeNetwork(ctx context.Context) error {
	if !s.store.Get().Settings.Bridge {
		if err := s.store.Update(func(st *State) error { st.Settings.Bridge = true; return nil }); err != nil {
			return err
		}
		s.changed()
	}
	return s.wait(ctx, 90*time.Second, errors.New("the network of this server could not be prepared for containers"), func() (bool, error) {
		s.svc.look()
		_, err := s.svc.containers()
		return err == nil && s.applyError() == "", nil
	})
}

// addressFree reports a device in the client network that has this address
// already. Two with the same address disturb each other in ways that are hard to
// find. The answer to ARP counts, as many devices don't answer a ping. mac is
// that of the service itself.
func (s *Server) addressFree(ctx context.Context, address, mac string) error {
	if s.sys.Dev {
		return nil
	}
	// Commands of a look around are not kept in the task.
	quiet := s.sys.with(context.WithoutCancel(s.ctx))
	quiet.run("ip", "neigh", "flush", "to", address)
	quiet.run("ping", "-n", "-q", "-c", "2", "-W", "1", address)
	out, err := quiet.run("ip", "-4", "neigh", "show", "to", address)
	if err != nil {
		return err
	}
	if m := neighborRE.FindStringSubmatch(out); m != nil && m[1] != mac {
		return fmt.Errorf("another device in the network already has the address %s. Its MAC address is %s. Choose another address", address, m[1])
	}
	return ctx.Err()
}

var neighborRE = regexp.MustCompile(`lladdr ([0-9a-f:]{17})`)

// serviceTemplate finds the shared template, or downloads it.
func (s *Server) serviceTemplate(ctx context.Context, id string, t *work) error {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	sys := v.kind().System
	use := func(x *Template) error {
		return s.store.Update(func(st *State) error {
			if v := st.service(id); v != nil {
				v.Template = x.ID
			}
			return nil
		})
	}
	var old *Template
	for _, x := range st.Templates {
		if x.Name == sys.Template || x.ID == v.Template {
			old = x
		}
	}
	if old != nil {
		if s.storage.Live(old.Storage).Online {
			return use(old)
		}
		return fmt.Errorf("the container template %q is on a storage that is not available", old.Name)
	}
	l, err := s.catalog(ctx, fromLXC)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(l, func(e catalogEntry) bool { return e.ID == sys.Image })
	if i < 0 {
		return errors.New("linuxcontainers.org has no " + sys.Name + " at the moment")
	}
	r, err := fetch(ctx, lxcImages+l[i].url)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	sum := newSumReader(&followed{r: r.Body, t: t, what: "Downloading " + sys.Name, total: max(r.ContentLength, l[i].Size)}, l[i].sum)
	x, err := s.makeTemplate(ctx, sum, v.Storage, sys.Template, "linuxcontainers.org", r.ContentLength, sum.check)
	if err != nil {
		return err
	}
	return use(x)
}

// followed shows the progress of a download.
type followed struct {
	r     io.Reader
	t     *work
	what  string
	n     int64
	total int64
	at    time.Time
}

func (f *followed) Read(b []byte) (int, error) {
	n, err := f.r.Read(b)
	f.n += int64(n)
	if f.total > 0 && time.Since(f.at) > time.Second {
		f.at = time.Now()
		f.t.progress(100*float64(f.n)/float64(f.total), f.what)
	}
	if err != nil {
		f.t.progress(0, "")
	}
	return n, err
}

// newestGLPI asks GitHub for the newest release of the version this server knows.
func newestGLPI(ctx context.Context) glpiRelease {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := fetch(ctx, githubAPI+"/repos/"+glpiRepo+"/releases?per_page=30")
	if err != nil {
		return knownGLPI
	}
	defer r.Body.Close()
	var l []struct {
		Tag    string `json:"tag_name"`
		Draft  bool   `json:"draft"`
		Pre    bool   `json:"prerelease"`
		Assets []struct {
			githubAsset
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	best := knownGLPI
	if json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&l) != nil {
		return best
	}
	for _, x := range l {
		if x.Draft || x.Pre || !strings.HasPrefix(x.Tag, "12.") || !newerVersion(x.Tag, best.Version) {
			continue
		}
		for _, a := range x.Assets {
			sum, ok := strings.CutPrefix(a.Digest, "sha256:")
			if ok && a.Name == "glpi-"+x.Tag+".tgz" && sha256RE.MatchString(sum) {
				best = glpiRelease{x.Tag, a.URL, sum, a.Size}
			}
		}
	}
	return best
}

// fetchGLPI gets the archive of GLPI, from the internet or from a storage. It
// returns nil when GLPI has the newest version already.
func (s *Server) fetchGLPI(ctx context.Context, own *fileRef, have string, t *work) (*os.File, string, error) {
	var src io.ReadCloser
	var sum hash.Hash
	rel := glpiRelease{}
	total := int64(0)
	if own != nil {
		if err := checkFilePath(own.File); err != nil {
			return nil, "", err
		}
		root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, own.Storage))
		if err != nil {
			return nil, "", errNoFile
		}
		defer root.Close()
		f, err := root.Open(own.File)
		if err != nil {
			return nil, "", errNoFile
		}
		if fi, err := f.Stat(); err == nil {
			total = fi.Size()
		}
		src = f
	} else {
		if rel = newestGLPI(ctx); have != "" && !newerVersion(rel.Version, have) {
			return nil, have, nil
		}
		r, err := fetch(ctx, rel.URL)
		if err != nil {
			return nil, "", err
		}
		src, sum, total = r.Body, sha256.New(), max(r.ContentLength, rel.Size)
	}
	defer src.Close()
	if total > 1<<30 {
		return nil, "", errors.New("this file is too large for the archive of GLPI")
	}
	f, err := os.CreateTemp("", "glpi-*.tgz")
	if err != nil {
		return nil, "", err
	}
	bad := func(err error) (*os.File, string, error) {
		f.Close()
		os.Remove(f.Name())
		return nil, "", err
	}
	var to io.Writer = f
	if sum != nil {
		to = io.MultiWriter(f, sum)
	}
	if _, err := io.Copy(to, io.LimitReader(&followed{r: src, t: t, what: "Downloading GLPI " + rel.Version, total: total}, 1<<30)); err != nil {
		return bad(cmp.Or(ctx.Err(), err))
	}
	if sum != nil && hex.EncodeToString(sum.Sum(nil)) != rel.Sum {
		return bad(errors.New("the checksum of the download is wrong"))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return bad(err)
	}
	if magic, _ := bufio.NewReader(f).Peek(2); string(magic) != "\x1f\x8b" {
		return bad(errors.New("this file is not the .tgz archive of a GLPI release"))
	}
	f.Seek(0, io.SeekStart)
	return f, rel.Version, nil
}

// installProgram puts the program into the container, or a new version over it.
func (s *Server) installProgram(ctx context.Context, st *State, v *Service, archive *os.File) error {
	switch v.Kind {
	case svcLDAP:
		if err := s.inService(ctx, v, svc.Vars{"BASE": v.LDAP.Base, "ORG": st.Settings.Domain, "DC": dcOf(v.LDAP.Base), "MIN_PASSWORD": fmt.Sprint(svc.MinPassword), "SCHEMA": svc.Schema(), "PROXY": s.proxyURL(st)}, "ldap"); err != nil {
			return err
		}
		return s.applyPart(ctx, v.ID, "app")
	case svcWiki:
		vars := svc.WikiFiles()
		vars["NAME"], vars["PROXY"] = st.fqdn(v), s.proxyURL(st)
		return s.inService(ctx, v, vars, "wiki")
	case svcZabbix:
		return s.inService(ctx, v, svc.Vars{"NAME": st.fqdn(v), "PROXY": s.proxyURL(st)}, "zabbix")
	case svcFlow:
		at := ""
		if archive != nil {
			h, err := s.svc.containers()
			if err != nil {
				return err
			}
			at = "/root/nfsen-ng.tar.gz"
			if err := h.Put(ctx, v.ID, at, archive); err != nil {
				return fmt.Errorf("the archive could not be copied into the container: %w", err)
			}
		}
		return s.inService(ctx, v, svc.Vars{"NAME": st.fqdn(v), "ARCHIVE": at, "PROXY": s.proxyURL(st)}, "netflow")
	case svcGLPI:
		at := ""
		if archive != nil {
			h, err := s.svc.containers()
			if err != nil {
				return err
			}
			at = "/root/glpi.tgz"
			if err := h.Put(ctx, v.ID, at, archive); err != nil {
				return fmt.Errorf("the archive could not be copied into the container: %w", err)
			}
		}
		return s.inService(ctx, v, svc.Vars{"NAME": st.fqdn(v), "ARCHIVE": at, "PROXY": s.proxyURL(st)}, "glpi")
	case svcHome: // a new version goes through newHome
		return s.installHome(ctx, st, v, "")
	case svcNodeRED:
		return s.installNode(ctx, st, v, archive)
	case svcMQTT:
		return s.inService(ctx, v, svc.Vars{"PROXY": s.proxyURL(st)}, "mqtt")
	case svcSyslog, svcDHCP, svcDNS, svcTFTP:
		return s.inService(ctx, v, svc.Vars{"PROXY": s.proxyURL(st)}, v.Kind)
	case svcWazuh:
		vars, err := s.wazuhVars(ctx, st, v)
		if err != nil {
			return err
		}
		return s.inService(ctx, v, vars, "wazuh")
	}
	return errors.New("unknown service")
}

// dcOf is the first part of a base such as dc=orch,dc=lan.
func dcOf(base string) string {
	x, _, _ := strings.Cut(strings.TrimPrefix(base, "dc="), ",")
	return x
}

// dropDisk deletes the disk of a service that does not run.
func (s *Server) dropDisk(v *Service) error {
	x := s.store.Get().storage(v.Storage)
	if x == nil {
		return errors.New("the storage of this service was removed")
	}
	if l := s.storage.Live(x.ID); !l.Online {
		return fmt.Errorf("the storage %q is not available: %s", x.Name, l.Error)
	}
	if err := s.storage.hold(x); err != nil {
		return err
	}
	defer s.storage.Kick()
	defer s.storage.release(x)
	root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, x.ID))
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(v.File); err != nil && !errors.Is(err, os.ErrNotExist) {
		return writeError(err)
	}
	return nil
}

// answers waits until the program of a service does what it is there for.
func (s *Server) answers(ctx context.Context, id string) error {
	var last error
	patience := 2 * time.Minute
	if v := s.store.Get().service(id); v != nil && (v.Kind == svcWazuh || v.Kind == svcHome) {
		patience = 10 * time.Minute // large programs
	}
	err := s.wait(ctx, patience, errors.New("it does not answer"), func() (bool, error) {
		last = s.ping(ctx, id)
		return last == nil, nil
	})
	if err != nil && last != nil && ctx.Err() == nil {
		return fmt.Errorf("the container runs, but the program does not answer: %w", last)
	}
	return err
}

func (s *Server) ping(ctx context.Context, id string) error {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	if v.boots() {
		if s.boot.moves.address(v.Kind) != v.Address {
			return nil // whether it works is seen when it takes over
		}
		return s.testBoot(ctx, st, v)
	}
	if v.Kind == svcLDAP {
		d, err := st.directory()
		if err != nil {
			return err
		}
		return d.Ping()
	}
	if v.Kind == svcWazuh {
		return st.tryWazuh(ctx, v)
	}
	if v.Kind == svcWiki {
		return st.pingWiki(ctx, v)
	}
	if v.Kind == svcFlow {
		return s.pingFlow(ctx, st, v)
	}
	if v.Kind == svcZabbix {
		return s.pingZabbix(ctx, st, v)
	}
	if v.Kind == svcMQTT {
		return s.pingMQTT(ctx, st, v)
	}
	if v.Kind == svcSyslog {
		return s.pingSyslog(ctx, v)
	}
	if v.Kind == svcHome {
		return s.pingHome(ctx, st, v)
	}
	if v.Kind == svcNodeRED {
		return s.pingNode(ctx, st, v)
	}
	l, err := st.glpiLogin(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := glpi.Open(ctx, l.Login)
	if err == nil {
		c.Close()
	}
	return err
}

// addFirst puts the administrator's own account into a new directory.
func (s *Server) addFirst(id string) error {
	st := s.store.Get()
	v := st.service(id)
	if v == nil || v.First == nil {
		return errors.New("the first account is missing")
	}
	pw, err := st.unseal(v.First.Password)
	if err != nil {
		return err
	}
	d, err := st.directory()
	if err != nil {
		return err
	}
	p := v.First.Person
	p.Groups = []string{svc.Administrators, svc.Users}
	if err := d.Put(&p, pw, true); err != nil {
		return err
	}
	if _, err := d.SignIn(p.User, pw); err != nil {
		return fmt.Errorf("the test sign-in as %s did not work: %w", p.User, err)
	}
	return nil
}

// ---- the GLPI page ----

// glpiLogin is how this server signs in to the GLPI that it deployed.
func (s *State) glpiLogin(v *Service) (*GLPISettings, error) {
	pw, err := s.unseal(v.GLPI.Password)
	if err != nil {
		return nil, err
	}
	token, err := s.unseal(v.GLPI.Token)
	if err != nil {
		return nil, err
	}
	url := "https://" + s.fqdn(v)
	g := &GLPISettings{Login: glpi.Login{Address: "https://" + v.Address, User: apiUser, Password: pw, AppToken: token, Link: url, Entity: -1}, URL: url, Service: v.ID}
	if v.OwnCert {
		g.Fingerprint = fingerprintOf(v.Cert)
	} else if s.ServiceCA != nil {
		g.CACert = s.ServiceCA.Cert
	}
	return g, nil
}

// fillGLPI tests the sign-in and puts it on the GLPI page. Without first it only
// keeps what this service filled in there up to date.
func (s *Server) fillGLPI(ctx context.Context, id string, first bool) error {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	if !first && (st.GLPI == nil || st.GLPI.Service != id) {
		return nil
	}
	g, err := st.glpiLogin(v)
	if err != nil {
		return err
	}
	c, err := glpi.Open(ctx, g.Login)
	if err != nil {
		return err
	}
	defer c.Close()
	if first {
		if err := c.TryOut(ctx); err != nil {
			return fmt.Errorf("a test entry could not be added to GLPI and removed again: %w", err)
		}
	}
	if l := c.Entities(); len(l) > 0 {
		g.EntityName = l[0].Name
	}
	return s.store.Update(func(st *State) error {
		if old := st.GLPI; old != nil && old.Service == id {
			g.Entity, g.EntityName = old.Entity, old.EntityName
		}
		st.GLPI = g
		return nil
	})
}

// ---- update ----

// updateService brings in the updates of the system and a new version of the program.
func (s *Server) updateService(from context.Context, id string, own *fileRef, backup string) (string, error) {
	v := s.store.Get().service(id)
	if v == nil {
		return "", errNoService
	}
	if v.State != svcReady || !s.svc.running(id) {
		return "", errors.New("start the service first")
	}
	return s.serviceTask(from, id, "Update "+v.name(), false, func(ctx context.Context, t *work) error {
		do := func(what string, f func(context.Context, *work) error) error {
			ctx, t := s.events.begin(ctx, 0, what)
			err := f(ctx, t)
			t.end(err)
			return err
		}
		if backup != "" {
			if err := do("Back it up first", func(ctx context.Context, t *work) error {
				_, err := s.backupService(ctx, id, backup, nil)
				return err
			}); err != nil {
				return err
			}
		}
		st := s.store.Get()
		defer s.packages(st, v)()
		if v.Kind == svcGLPI {
			var archive *os.File
			if err := do(doGLPI, func(ctx context.Context, t *work) (err error) {
				archive, _, err = s.fetchGLPI(ctx, own, v.Version, t)
				if err == nil && archive == nil {
					t.note("GLPI " + v.Version + " is the newest version.")
				}
				return err
			}); err != nil {
				return err
			}
			if archive != nil {
				defer os.Remove(archive.Name())
				defer archive.Close()
				if err := do(doProgram, func(ctx context.Context, t *work) error { return s.installProgram(ctx, st, v, archive) }); err != nil {
					return err
				}
				if err := s.applyPart(ctx, id, "app"); err != nil {
					return err
				}
			}
		}
		if v.Kind == svcWazuh {
			if err := do(doProgram, func(ctx context.Context, t *work) error { return s.installProgram(ctx, st, v, nil) }); err != nil {
				return err
			}
			if err := do(doAgents, func(ctx context.Context, t *work) error { return s.fetchWazuhAgents(ctx, id, t) }); err != nil {
				return err
			}
		}
		if err := do("Install the updates of "+v.kind().System.Name, func(ctx context.Context, t *work) error {
			return s.inService(ctx, v, svc.Vars{"PROXY": s.proxyURL(st)}, "update")
		}); err != nil {
			return err
		}
		if v.Kind == svcWiki || v.Kind == svcMQTT || v.Kind == svcZabbix || v.Kind == svcSyslog || v.boots() { // the program is one of these packages, and its database may have to follow
			if err := do(doProgram, func(ctx context.Context, t *work) error { return s.installProgram(ctx, st, v, nil) }); err != nil {
				return err
			}
		}
		if v.Kind == svcFlow || v.Kind == svcNodeRED { // its version is the one that came with this server
			if err := do(doProgram, func(ctx context.Context, t *work) error {
				archive, err := s.builtIn(v.Kind)
				if err != nil {
					return err
				}
				defer archive.Close()
				return s.installProgram(ctx, st, v, archive)
			}); err != nil {
				return err
			}
		}
		if v.Kind == svcHome {
			if _, err := s.newHome(ctx, id, do); err != nil {
				return err
			}
		}
		if v.Kind != svcLDAP && v.Kind != svcGLPI {
			if err := s.applyPart(ctx, id, "app"); err != nil {
				return err
			}
		}
		if err := do(doSeal, func(ctx context.Context, t *work) error {
			return s.inService(ctx, v, svc.Vars{"PROXY": s.proxyURL(st)}, "seal")
		}); err != nil {
			return err
		}
		if err := do(doRestart, func(ctx context.Context, t *work) error {
			if err := s.stopService(ctx, id); err != nil {
				return err
			}
			if err := s.startService(ctx, id); err != nil {
				return err
			}
			return s.answers(ctx, id)
		}); err != nil {
			return err
		}
		if err := s.store.Update(func(st *State) error {
			if v := st.service(id); v != nil {
				v.Updated = time.Now()
			}
			return nil
		}); err != nil {
			return err
		}
		if x := s.store.Get().service(id); x != nil && x.Wazuh != nil && x.Version != v.Version {
			n, err := s.queueWazuh(ctx, false, func(w *WinPC) bool { return w.Wazuh != "" && w.Wazuh != x.Version })
			if err != nil {
				t.note("Not every agent can be updated: " + err.Error())
			}
			if n > 0 {
				t.note(fmt.Sprintf("%d computers get the agent %s, too.", n, x.Version))
			}
		}
		return nil
	})
}
