package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/signin"
	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// Node-RED, where flows connect sensors, buttons and programs with each other.
// It comes with this server, see image/16-node-red.sh, and data/nodered.sh puts it
// into its container.

var (
	nodeProfiles = []string{"Viewer", "Editor"}
	nodeRights   = []groupRight{{svc.ReadOnly, "Viewer"}, {"technicians", "Viewer"}, {svc.Administrators, "Editor"}}
)

type nodeService struct {
	// Open lets everybody in the network use the pages and addresses that flows
	// offer. The editor always needs a sign-in.
	Open   bool         `json:"open"`
	Rights []groupRight `json:"rights"`
}

// signInFile is what orch-signin reads in the container of a service.
func (s *State) signInFile(v *Service) (string, error) {
	c := signin.Config{Rights: []signin.Right{}, Order: v.kind().Profiles}
	if l := s.ldap(); l != nil {
		pw, err := s.unseal(v.Bind)
		if err != nil {
			return "", err
		}
		c.Host, c.Base, c.Password, c.CA = s.fqdn(l), l.LDAP.Base, pw, "/etc/ssl/certs/ca-certificates.crt"
		c.User = (&svc.Directory{Base: l.LDAP.Base}).Service(v.Kind)
		for _, r := range *v.rights() {
			c.Rights = append(c.Rights, signin.Right(r))
		}
	}
	b, err := json.Marshal(c)
	return string(b), err
}

// sendFile copies a file of this server into the container. The script after it
// puts it into its place.
func (s *Server) sendFile(ctx context.Context, v *Service, to string, r io.Reader) error {
	h, err := s.svc.containers()
	if err == nil {
		err = h.Put(ctx, v.ID, to, r)
	}
	if err != nil {
		return fmt.Errorf("a file could not be copied into the container: %w", err)
	}
	return nil
}

// putSignIn copies orch-signin.
func (s *Server) putSignIn(ctx context.Context, v *Service) (string, error) {
	f, err := os.Open(s.cfg.SignIn)
	if err != nil {
		return "", errors.New("this server was built without its program for the sign-in")
	}
	defer f.Close()
	const to = "/root/orch-signin"
	return to, s.sendFile(ctx, v, to, f)
}

func (s *Server) installNode(ctx context.Context, st *State, v *Service, archive *os.File) error {
	vars := svc.Vars{"NAME": st.fqdn(v), "PROXY": s.proxyURL(st), "ARCHIVE": "", "SIGNIN": ""}
	if archive != nil {
		vars["ARCHIVE"] = "/root/node-red.tar.gz"
		if err := s.sendFile(ctx, v, vars["ARCHIVE"], archive); err != nil {
			return err
		}
		var err error
		if vars["SIGNIN"], err = s.putSignIn(ctx, v); err != nil {
			return err
		}
	}
	return s.inService(ctx, v, vars, "nodered")
}

func (s *State) nodeSetup(v *Service) (svc.Vars, error) {
	in, err := s.apacheSignIn(v)
	if err != nil {
		return nil, err
	}
	for k, x := range svc.NodeREDFiles() {
		in[k] = x
	}
	if v.Node.Open {
		in["OPEN"] = "1"
	} else {
		in["OPEN"] = ""
	}
	in["USER"] = v.App.User
	if in["PASSWORD"], err = s.unseal(v.App.Password); err != nil {
		return nil, err
	}
	in["PEOPLE"], err = s.signInFile(v)
	return in, err
}

// webPage tells whether the page of a service opens and has a text in it.
func (s *State) webPage(ctx context.Context, v *Service, path, text string) error {
	r, err := http.NewRequestWithContext(ctx, "GET", "https://"+s.fqdn(v)+path, nil)
	if err != nil {
		return err
	}
	a, err := s.webClient(v).Do(r)
	if err != nil {
		return err
	}
	defer a.Body.Close()
	b, err := io.ReadAll(io.LimitReader(a.Body, 4<<20))
	if err == nil && (a.StatusCode != http.StatusOK || !strings.Contains(string(b), text)) {
		err = fmt.Errorf("the web page answers with %s", a.Status)
	}
	return err
}

// pingNode opens the editor and signs in to it.
func (s *Server) pingNode(ctx context.Context, st *State, v *Service) error {
	return cmp.Or(st.webPage(ctx, v, "/editor/", "Node-RED"), s.talkToNode(ctx, st, v, false))
}

func (s *Server) talkToNode(ctx context.Context, st *State, v *Service, mqtt bool) error {
	pw, err := st.unseal(v.App.Password)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(m{"user": v.App.User, "password": pw, "mqtt": mqtt})
	return s.inService(ctx, v, svc.Vars{"INPUT": string(b)}, "nodered-try")
}

// ---- the MQTT broker for other services ----

// mqttUser is the account that a service has at the broker, if it uses it.
func (v *Service) mqttUser() string {
	return map[string]string{svcNodeRED: mqttNodeRED, svcHome: mqttHome}[v.Kind]
}

// connectMQTT tells a service how to reach the broker of this server.
func (s *Server) connectMQTT(ctx context.Context, st *State, v *Service) error {
	l, err := st.mqttLogin(v.mqttUser())
	if l == nil || err != nil {
		return err
	}
	if v.Kind == svcHome {
		return s.connectHome(ctx, st, v, l)
	}
	if err := s.inService(ctx, v, svc.Vars{"MQTT_HOST": l.Host, "MQTT_PORT": mqttTLS, "MQTT_USER": l.User, "MQTT_PASSWORD": l.Password}, "nodered-mqtt"); err != nil {
		return err
	}
	return s.talkToNode(ctx, st, v, true)
}
