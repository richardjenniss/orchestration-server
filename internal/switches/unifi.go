package switches

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The UniFi Network controller. It writes the whole configuration of its
// switches, so a change belongs there and not on the switch. Its official API
// can't change the VLANs of a port (as of version 10.3, it can only turn the
// power of a port off and on), so this uses the one that its own web page uses.
// A later version may change that one. So what is not understood is an error,
// and every change is read again.
//
// A port carries all VLANs, none, or all but those in a list. A port that
// carries all gets a new VLAN at once. The controller adds it to the lists of the
// others by itself, a moment after its creation.

type uniFi struct {
	l     Login
	h     *http.Client
	base  string // https://host:port
	api   string // with the prefix of UniFi OS
	csrf  string
	nets  []uniNet
	ports map[string][]map[string]json.RawMessage // port_overrides by device
	ids   map[string]string
}

type uniNet struct {
	ID      string `json:"_id"`
	Name    string `json:"name"`
	Purpose string `json:"purpose"`
	Enabled *bool  `json:"enabled"`
	Tagged  bool   `json:"vlan_enabled"`
	VLAN    any    `json:"vlan"`
}

func (n *uniNet) vlan() int {
	switch v := n.VLAN.(type) {
	case float64:
		if n.Tagged {
			return int(v)
		}
	case string:
		if i, err := strconv.Atoi(v); err == nil && n.Tagged {
			return i
		}
	}
	return 1
}

// lan tells whether a switch port can be in this network.
func (n *uniNet) lan() bool {
	return slices.Contains([]string{"corporate", "guest", "vlan-only"}, n.Purpose)
}

// uniPort are the settings of a port, or of a profile for ports.
type uniPort struct {
	ID       string   `json:"_id"`
	Name     string   `json:"name"`
	Index    int      `json:"port_idx"`
	Profile  string   `json:"portconf_id"`
	Mode     string   `json:"op_mode"`
	Forward  string   `json:"forward"`
	Tagged   string   `json:"tagged_vlan_mgmt"`
	Native   string   `json:"native_networkconf_id"`
	Excluded []string `json:"excluded_networkconf_ids"`
}

const (
	carriesAll = iota
	carriesNone
	carriesList
)

func (p *uniPort) carries() int {
	switch {
	case p.Tagged == "block_all" || p.Tagged == "" && (p.Forward == "native" || p.Forward == "disabled"):
		return carriesNone
	case p.Tagged == "custom" || p.Tagged == "" && p.Forward == "customize":
		return carriesList
	}
	return carriesAll
}

type uniDevice struct {
	ID        string                       `json:"_id"`
	MAC       string                       `json:"mac"`
	Name      string                       `json:"name"`
	Model     string                       `json:"model"`
	Version   string                       `json:"version"`
	Type      string                       `json:"type"`
	IP        string                       `json:"ip"`
	State     int                          `json:"state"`
	Adopted   bool                         `json:"adopted"`
	Overrides []map[string]json.RawMessage `json:"port_overrides"`
	Table     []struct {
		Index     int         `json:"port_idx"`
		Name      string      `json:"name"`
		Up        bool        `json:"up"`
		Enable    bool        `json:"enable"`
		Speed     int         `json:"speed"`
		Network   string      `json:"network_name"`
		Rx        json.Number `json:"rx_bytes"`
		Tx        json.Number `json:"tx_bytes"`
		RxErrors  json.Number `json:"rx_errors"`
		TxErrors  json.Number `json:"tx_errors"`
		RxDropped json.Number `json:"rx_dropped"`
		TxDropped json.Number `json:"tx_dropped"`
		MACs      []struct {
			MAC    string `json:"mac"`
			Static bool   `json:"static"`
		} `json:"mac_table"`
	} `json:"port_table"`
	Uplink struct {
		MAC    string `json:"uplink_mac"`
		Remote int    `json:"uplink_remote_port"`
		Index  int    `json:"port_idx"`
	} `json:"uplink"`
}

func openUniFi(ctx context.Context, l Login) (Switch, error) {
	u := &uniFi{l: l}
	jar, _ := cookiejar.New(nil)
	u.h = &http.Client{Jar: jar, Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: pinned(l.Cert, &u.l.Cert), TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if err := u.find(ctx); err != nil {
		u.Close()
		return nil, err
	}
	if err := u.signIn(ctx); err != nil {
		u.Close()
		return nil, err
	}
	return u, nil
}

func (u *uniFi) Login() Login { return u.l }
func (u *uniFi) Close()       { u.h.CloseIdleConnections() }

// find looks where the controller answers: on a UniFi console, as the program on
// its own, or as UniFi OS Server.
func (u *uniFi) find(ctx context.Context) error {
	ports, cert := []int{443, 8443, 11443}, u.l.Cert
	if u.l.Port != 0 {
		ports = []int{u.l.Port}
	}
	for _, p := range ports {
		u.l.Cert = cert // what was seen on another port is another service
		base := "https://" + net.JoinHostPort(u.l.Address, strconv.Itoa(p))
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(pctx, "GET", base+"/", nil)
		if err != nil {
			cancel()
			return err
		}
		res, err := u.h.Do(req)
		if errors.Is(err, errCert) {
			cancel()
			return errCert
		}
		if err != nil {
			cancel()
			continue
		}
		io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		cancel()
		switch {
		case res.StatusCode == http.StatusOK:
			u.api = base + "/proxy/network"
		case res.StatusCode == http.StatusFound && strings.Contains(res.Header.Get("Location"), "/manage"):
			u.api = base
			if u.l.APIKey != "" {
				return errors.New("this controller doesn't run on UniFi OS, and then it takes no API key. Enter a user name and password of a local administrator")
			}
		default:
			continue
		}
		u.base, u.l.Port = base, p
		return nil
	}
	return fmt.Errorf("no UniFi controller answers at %s. Enter the address of the console or of the computer with UniFi Network, and not that of a switch. With another port than 443, 8443 or 11443, add it, such as 10.77.0.5:8444", u.l.Address)
}

var errUniSession = errors.New("the controller ended the session")

func (u *uniFi) signIn(ctx context.Context) error {
	if u.l.APIKey != "" {
		return nil
	}
	at := u.base + "/api/login"
	if u.api != u.base {
		at = u.base + "/api/auth/login"
	}
	status, _, err := u.send(ctx, "POST", at, map[string]any{"username": u.l.User, "password": u.l.Password})
	switch {
	case err != nil:
		return err
	case status == 429:
		return errors.New("the controller allows no more sign-ins for now. Try again in a few minutes")
	case status == 499 || status == 400 && u.api == u.base || status == 401 || status == 403:
		return errors.New("the controller rejected the user name or password. Use a local administrator (\"Restrict to local access only\"), because an account of ui.com asks for a second factor")
	case status != 200:
		return fmt.Errorf("the controller answered the sign-in with error %d", status)
	}
	return nil
}

func (u *uniFi) send(ctx context.Context, method, url string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if u.l.APIKey != "" {
		req.Header.Set("X-API-KEY", u.l.APIKey)
	}
	if u.csrf != "" {
		req.Header.Set("X-CSRF-Token", u.csrf)
	}
	res, err := u.h.Do(req)
	if err != nil {
		if errors.Is(err, errCert) {
			return 0, nil, errCert
		}
		return 0, nil, fmt.Errorf("the UniFi controller at %s doesn't answer", u.l.Address)
	}
	defer res.Body.Close()
	if t := cmp.Or(res.Header.Get("X-Updated-CSRF-Token"), res.Header.Get("X-CSRF-Token")); t != "" {
		u.csrf = t
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	return res.StatusCode, b, err
}

var uniHints = map[string]string{
	"api.err.NoPermission":   "this account may not change the network. Give it the role of an administrator of UniFi Network",
	"api.err.NoSiteContext":  "there is no such site on the controller",
	"api.err.VlanUsed":       "the controller says that this VLAN is in use already",
	"api.err.InvalidPayload": "the controller didn't accept the change. Maybe this version of UniFi Network wants it in another way",
}

func (u *uniFi) call(ctx context.Context, method, path string, body, out any) error {
	url := u.api + "/api/s/" + u.l.Site + "/" + path
	status, b, err := u.send(ctx, method, url, body)
	if err == nil && status == 401 && u.l.APIKey == "" {
		if err = u.signIn(ctx); err == nil {
			status, b, err = u.send(ctx, method, url, body)
		}
	}
	if err != nil {
		return err
	}
	var in struct {
		Meta struct {
			RC  string `json:"rc"`
			Msg string `json:"msg"`
		} `json:"meta"`
		Data json.RawMessage `json:"data"`
	}
	bad := json.Unmarshal(b, &in) != nil
	switch {
	case in.Meta.Msg != "" && in.Meta.RC != "ok":
		if h := uniHints[in.Meta.Msg]; h != "" {
			return errors.New(h)
		}
		return fmt.Errorf("the controller answered: %s", in.Meta.Msg)
	case status == 401 && u.l.APIKey != "":
		return errors.New("the controller rejected the API key")
	case status == 401:
		return errUniSession
	case status == 403:
		return errors.New(uniHints["api.err.NoPermission"])
	case status != 200:
		return fmt.Errorf("the controller answered with error %d", status)
	case bad || in.Meta.RC != "ok":
		return errors.New("the controller's answer makes no sense. Maybe this version of UniFi Network works in another way")
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(in.Data, out); err != nil {
		return fmt.Errorf("the controller's answer about %s makes no sense. Maybe this version of UniFi Network works in another way", path)
	}
	return nil
}

// do is a call that changes something.
func (u *uniFi) do(ctx context.Context, method, path string, body any) error {
	err := u.call(ctx, method, path, body, nil)
	line := method + " " + u.api + "/api/s/" + u.l.Site + "/" + path
	if body != nil {
		b, _ := json.Marshal(body)
		line += " " + string(b)
	}
	trace.Note(ctx, line, "", err)
	return err
}

func (u *uniFi) networks(ctx context.Context) error {
	u.nets = nil
	var l []uniNet
	if err := u.call(ctx, "GET", "rest/networkconf", nil, &l); err != nil {
		return err
	}
	u.nets = slices.DeleteFunc(l, func(n uniNet) bool { return !n.lan() })
	return nil
}

func (u *uniFi) network(vlan int) *uniNet {
	for i := range u.nets {
		if n := &u.nets[i]; n.vlan() == vlan && (n.Enabled == nil || *n.Enabled) {
			return n
		}
	}
	return nil
}

func (u *uniFi) Read(ctx context.Context) ([]*Device, error) {
	if err := u.networks(ctx); err != nil {
		return nil, err
	}
	var devs []uniDevice
	var profiles []uniPort
	var people []struct {
		MAC    string `json:"mac"`
		Switch string `json:"sw_mac"`
		Port   int    `json:"sw_port"`
		Wired  bool   `json:"is_wired"`
	}
	if err := u.call(ctx, "GET", "stat/device", nil, &devs); err != nil {
		return nil, err
	}
	if err := u.call(ctx, "GET", "rest/portconf", nil, &profiles); err != nil {
		return nil, err
	}
	if err := u.call(ctx, "GET", "stat/sta", nil, &people); err != nil {
		return nil, err
	}
	known, byID := map[int]string{1: ""}, map[string]int{}
	for _, n := range u.nets {
		if n.Enabled == nil || *n.Enabled {
			known[n.vlan()] = n.Name
		}
		byID[n.ID] = n.vlan()
	}
	u.ports, u.ids = map[string][]map[string]json.RawMessage{}, map[string]string{}
	out := []*Device{}
	for _, x := range devs {
		router := x.Type == "udm"
		if !x.Adopted || x.Type != "usw" && !router || len(x.Table) == 0 {
			continue
		}
		mac := strings.ToLower(x.MAC)
		d := &Device{ID: mac, Name: cmp.Or(x.Name, x.Model, mac), Model: "UniFi " + x.Model, Version: x.Version, Address: x.IP, Own: []string{mac}, VLANs: known, MaxVLAN: 4018}
		u.ports[mac], u.ids[mac] = x.Overrides, x.ID
		own := map[int]uniPort{}
		for _, o := range x.Overrides {
			var p uniPort
			b, _ := json.Marshal(o)
			if err := json.Unmarshal(b, &p); err != nil {
				return nil, fmt.Errorf("the settings of a port of %s make no sense. Maybe this version of UniFi Network works in another way", d.Name)
			}
			own[p.Index] = p
		}
		for _, t := range x.Table {
			o := own[t.Index]
			n := func(a, b json.Number) uint64 { x, _ := a.Float64(); y, _ := b.Float64(); return uint64(x + y) }
			p := Port{ID: strconv.Itoa(t.Index), Name: fmt.Sprintf("Port %d", t.Index), Up: t.Up, Enabled: t.Enable || o.Forward != "disabled", SpeedMb: t.Speed,
				RxBytes: n(t.Rx, "0"), TxBytes: n(t.Tx, "0"), Errors: n(t.RxErrors, t.TxErrors), Drops: n(t.RxDropped, t.TxDropped), Untagged: 1}
			if t.Name != "" && t.Name != p.Name {
				p.Alias = t.Name
			}
			if !p.Up {
				p.SpeedMb = 0
			}
			what := p.Name + " of " + d.Name
			if o.Profile != "" {
				i := slices.IndexFunc(profiles, func(y uniPort) bool { return y.ID == o.Profile })
				if i < 0 {
					p.Fixed = what + " has a port profile that the controller doesn't show"
				} else {
					o = profiles[i]
					p.Fixed = fmt.Sprintf("%s has the port profile %q in UniFi. Other ports may have it too, so change it there, or take it off this port", what, o.Name)
				}
			}
			switch {
			case router && strings.HasPrefix(t.Network, "wan"):
				p.Fixed = what + " leads to the internet, and has no VLANs that could be set here"
				o = uniPort{Tagged: "block_all"}
			case o.Mode == "mirror":
				p.Fixed = what + " shows the traffic of another port (mirroring)"
			case o.Forward == "disabled":
				p.Fixed = what + " is turned off in UniFi"
			case x.State != 1 && x.State != 5: // 5: it takes over its new settings
				p.Fixed = d.Name + " is not connected to the UniFi controller now"
			}
			if v, ok := byID[o.Native]; ok {
				p.Untagged = v
			}
			switch o.carries() {
			case carriesAll:
				p.All = true
			case carriesList:
				for v := range known {
					if n := u.network(v); n != nil && v != p.Untagged && !slices.Contains(o.Excluded, n.ID) {
						p.Tagged = append(p.Tagged, v)
					}
				}
				slices.Sort(p.Tagged)
			}
			if o.carries() != carriesNone {
				d.Spreads = append(d.Spreads, p.ID)
			}
			for _, m := range t.MACs {
				if !m.Static {
					p.MACs = append(p.MACs, strings.ToLower(m.MAC))
				}
			}
			d.Ports = append(d.Ports, p)
		}
		if router { // it doesn't matter to which port something goes inside
			d.Router = "router"
			d.Ports = append(d.Ports, Port{ID: d.Router, Name: "The router itself", All: true, Untagged: 1, Enabled: true, Fixed: "the router itself"})
		}
		out = append(out, d)
	}
	behind := func(dev string, port int, mac string) {
		for _, d := range out {
			if d.ID == strings.ToLower(dev) {
				// The controller remembers a machine for a while after it was unplugged.
				if p, mac := d.Port(strconv.Itoa(port)), strings.ToLower(mac); p != nil && p.Up && mac != "" && mac != d.ID && !slices.Contains(p.MACs, mac) {
					p.MACs = append(p.MACs, mac)
				}
			}
		}
	}
	for _, p := range people {
		if p.Wired {
			behind(p.Switch, p.Port, p.MAC)
		}
	}
	for _, x := range devs { // the cables between the devices
		if x.Adopted && x.Uplink.MAC != "" {
			behind(x.Uplink.MAC, x.Uplink.Remote, x.MAC)
			behind(x.MAC, x.Uplink.Index, x.Uplink.MAC)
		}
	}
	return out, nil
}

// list is how a port with this entry carries a list of VLANs. The controller wants
// those that it does not carry.
func (u *uniFi) list(o map[string]json.RawMessage, vlan int, on bool) bool {
	var p uniPort
	b, _ := json.Marshal(o)
	json.Unmarshal(b, &p)
	n := u.network(vlan)
	if n == nil {
		return false
	}
	out := []string{}
	switch p.carries() {
	case carriesAll:
		if on {
			return false
		}
	case carriesNone:
		if !on {
			return false
		}
		for _, x := range u.nets {
			if x.ID != p.Native && (p.Native != "" || x.vlan() != 1) {
				out = append(out, x.ID)
			}
		}
	case carriesList:
		out = append(out, p.Excluded...)
	}
	was := slices.Contains(out, n.ID)
	if was != on {
		return false
	}
	if out = slices.DeleteFunc(out, func(id string) bool { return id == n.ID }); !on {
		out = append(out, n.ID)
	}
	o["excluded_networkconf_ids"], _ = json.Marshal(out)
	o["tagged_vlan_mgmt"], o["forward"] = json.RawMessage(`"custom"`), json.RawMessage(`"customize"`)
	return true
}

// uniSettle is how long the controller gets to change its ports after a new VLAN.
var uniSettle = 2 * time.Second

func (u *uniFi) Change(ctx context.Context, c Change) (done Done, err error) {
	quiet := trace.Off(ctx)
	l, err := u.Read(quiet)
	if err != nil {
		return done, err
	}
	i := slices.IndexFunc(l, func(d *Device) bool { return d.ID == c.Device })
	if i < 0 {
		return done, errors.New("the UniFi controller doesn't know this switch any more")
	}
	d := l[i]
	if c.On {
		for _, id := range c.Ports {
			p := d.Port(id)
			if p == nil {
				return done, fmt.Errorf("%s has no port %s any more", d.Name, id)
			}
			if err := d.Refuses(p, c.VLAN); err != nil {
				return done, err
			}
		}
		if _, known := d.VLANs[c.VLAN]; !known {
			name := named(c)
			if slices.ContainsFunc(u.nets, func(n uniNet) bool { return strings.EqualFold(n.Name, name) }) {
				name = fmt.Sprintf("%s (VLAN %d)", name, c.VLAN)
			}
			// Only the VLAN: with the other kinds, UniFi adds a DHCP server.
			if err := u.do(ctx, "POST", "rest/networkconf", map[string]any{"name": name, "purpose": "vlan-only", "enabled": true, "vlan_enabled": true, "vlan": c.VLAN}); err != nil {
				return done, err
			}
			done.Created = true
			// A moment later, the controller leaves the new VLAN out of each port that
			// has a list of its own.
			select {
			case <-ctx.Done():
				return done, ctx.Err()
			case <-time.After(uniSettle):
			}
			if _, err := u.Read(quiet); err != nil {
				return done, err
			}
		}
	}
	// The list is replaced as a whole, so everything in it goes back as it came.
	all := u.ports[d.ID]
	for _, o := range all {
		var p uniPort
		b, _ := json.Marshal(o)
		json.Unmarshal(b, &p)
		if id := strconv.Itoa(p.Index); slices.Contains(c.Ports, id) && p.Profile == "" && u.list(o, c.VLAN, c.On) {
			done.Ports = append(done.Ports, id)
		}
	}
	if len(done.Ports) > 0 {
		if err := u.do(ctx, "PUT", "rest/device/"+u.ids[d.ID], map[string]any{"port_overrides": all}); err != nil {
			done.Ports = nil
			return done, err
		}
	}
	if n := u.network(c.VLAN); !c.On && c.Undo != nil && c.Undo.Created && n != nil && n.Purpose == "vlan-only" {
		if err := u.do(ctx, "DELETE", "rest/networkconf/"+n.ID, nil); err != nil {
			return done, err
		}
		done.Created = true
	}
	return done, nil
}

func (u *uniFi) CanWrite(ctx context.Context) (string, error) {
	var me []struct {
		Role  string `json:"site_role"`
		Super bool   `json:"is_super"`
	}
	if err := u.call(ctx, "GET", "self", nil, &me); err != nil || len(me) == 0 || me[0].Role == "" && !me[0].Super {
		return "The controller doesn't tell what this account or key may do, so the first change will show it.", nil
	}
	if me[0].Role != "admin" && !me[0].Super {
		return "", errors.New("this account may only read. Give it the role of an administrator of UniFi Network")
	}
	return "", nil
}
