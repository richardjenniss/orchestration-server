// Package netscan reads a network device over SNMP and finds out which kind of
// socket each of its ports has. Only Writer, which is for internal/switches,
// sends anything else than read requests.
package netscan

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gosnmp/gosnmp"
)

// Access is how to reach a device and sign in to it.
type Access struct {
	Address   string `json:"address"`
	Port      int    `json:"port"`
	Version   string `json:"version"` // "1", "2c" or "3"
	Community string `json:"community,omitempty"`
	User      string `json:"user,omitempty"`
	AuthProto string `json:"authProto,omitempty"` // empty for none
	AuthKey   string `json:"authKey,omitempty"`
	PrivProto string `json:"privProto,omitempty"` // empty for none
	PrivKey   string `json:"privKey,omitempty"`
}

var authProtos = map[string]gosnmp.SnmpV3AuthProtocol{"SHA": gosnmp.SHA, "SHA-256": gosnmp.SHA256, "SHA-512": gosnmp.SHA512, "MD5": gosnmp.MD5}

// Devices disagree on how to stretch a password to 256 bits. gosnmp's AES256C
// is the way that Cisco and most others use.
var privProtos = map[string]gosnmp.SnmpV3PrivProtocol{"AES-128": gosnmp.AES, "AES-256": gosnmp.AES256C, "AES-256 (Blumenthal)": gosnmp.AES256, "DES": gosnmp.DES}

var hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,251}[A-Za-z0-9])?$`)

func (a *Access) Validate() error {
	a.Address = strings.TrimSpace(a.Address)
	if _, err := netip.ParseAddr(a.Address); err != nil && !hostRE.MatchString(a.Address) {
		return errors.New("enter the device's address or DNS name")
	}
	if a.Port == 0 {
		a.Port = 161
	}
	if a.Port < 1 || a.Port > 65535 {
		return errors.New("the SNMP port is not valid")
	}
	switch a.Version {
	case "1", "2c":
		if a.Community == "" {
			return errors.New("enter the SNMP community")
		}
		a.User, a.AuthProto, a.AuthKey, a.PrivProto, a.PrivKey = "", "", "", "", ""
	case "3":
		a.Community = ""
		if a.User == "" {
			return errors.New("enter the SNMPv3 user name")
		}
		if a.AuthProto == "" {
			a.AuthKey, a.PrivProto = "", ""
		} else if authProtos[a.AuthProto] == 0 {
			return errors.New("unknown authentication protocol")
		} else if len(a.AuthKey) < 8 {
			return errors.New("the authentication password needs at least 8 characters")
		}
		if a.PrivProto == "" {
			a.PrivKey = ""
		} else if privProtos[a.PrivProto] == 0 {
			return errors.New("unknown privacy protocol")
		} else if len(a.PrivKey) < 8 {
			return errors.New("the privacy password needs at least 8 characters")
		}
	default:
		return errors.New("choose the SNMP version")
	}
	return nil
}

// value is an int64, a []byte, or a string for an object identifier. It is
// nil when the device has no such object.
type value any

type entry struct {
	index string
	v     value
}

type source interface {
	get(oid string) (value, error)
	walk(base string) ([]entry, error)
}

type client struct{ g *gosnmp.GoSNMP }

func dial(ctx context.Context, a *Access) (*client, error) {
	target := a.Address
	if _, err := netip.ParseAddr(target); err != nil {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, target)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("%s can't be found in DNS", target)
		}
		target = ips[0].String()
		for _, ip := range ips { // devices are nearly always managed over IPv4
			if ip.IP.To4() != nil {
				target = ip.String()
				break
			}
		}
	}
	g := &gosnmp.GoSNMP{Target: target, Port: uint16(a.Port), Transport: "udp", Context: ctx, Timeout: 3 * time.Second, Retries: 2,
		MaxOids: 60, Version: gosnmp.Version2c, Community: a.Community}
	switch a.Version {
	case "1":
		g.Version = gosnmp.Version1
	case "3":
		p := &gosnmp.UsmSecurityParameters{UserName: a.User, AuthenticationProtocol: gosnmp.NoAuth, PrivacyProtocol: gosnmp.NoPriv}
		g.Version, g.SecurityModel, g.SecurityParameters, g.MsgFlags = gosnmp.Version3, gosnmp.UserSecurityModel, p, gosnmp.NoAuthNoPriv
		if a.AuthProto != "" {
			p.AuthenticationProtocol, p.AuthenticationPassphrase, g.MsgFlags = authProtos[a.AuthProto], a.AuthKey, gosnmp.AuthNoPriv
		}
		if a.PrivProto != "" {
			p.PrivacyProtocol, p.PrivacyPassphrase, g.MsgFlags = privProtos[a.PrivProto], a.PrivKey, gosnmp.AuthPriv
		}
	}
	if err := g.Connect(); err != nil {
		return nil, err
	}
	return &client{g}, nil
}

func (c *client) close() {
	if c.g.Conn != nil {
		c.g.Conn.Close()
	}
}

func convert(p gosnmp.SnmpPDU) value {
	switch p.Type {
	case gosnmp.NoSuchObject, gosnmp.NoSuchInstance, gosnmp.EndOfMibView, gosnmp.Null:
		return nil
	case gosnmp.ObjectIdentifier:
		s, _ := p.Value.(string)
		return strings.TrimPrefix(s, ".")
	case gosnmp.IPAddress:
		s, _ := p.Value.(string)
		if a, err := netip.ParseAddr(s); err == nil {
			return a.AsSlice()
		}
		return []byte{}
	}
	switch v := p.Value.(type) {
	case []byte:
		return v
	case string:
		return []byte(v)
	case float32, float64:
		return nil
	}
	return gosnmp.ToBigInt(p.Value).Int64()
}

func (c *client) get(oid string) (value, error) {
	r, err := c.g.Get([]string{"." + oid})
	if err != nil {
		return nil, err
	}
	if r.Error != gosnmp.NoError || len(r.Variables) == 0 {
		return nil, nil
	}
	return convert(r.Variables[0]), nil
}

func (c *client) walk(base string) (out []entry, err error) {
	cur, last := base, []uint64(nil)
	for {
		var r *gosnmp.SnmpPacket
		if c.g.Version == gosnmp.Version1 {
			r, err = c.g.GetNext([]string{"." + cur})
		} else {
			r, err = c.g.GetBulk([]string{"." + cur}, 0, 25)
		}
		if err != nil {
			return nil, err
		}
		if r.Error != gosnmp.NoError || len(r.Variables) == 0 {
			return out, nil
		}
		for _, p := range r.Variables {
			oid := strings.TrimPrefix(p.Name, ".")
			index, inside := strings.CutPrefix(oid, base+".")
			v, key := convert(p), numbers(oid)
			if v == nil || !inside || !after(key, last) {
				return out, nil // the end of the table, or a device that loops
			}
			out = append(out, entry{index, v})
			cur, last = oid, key
		}
	}
}

func numbers(oid string) []uint64 {
	var out []uint64
	for _, p := range strings.Split(oid, ".") {
		n, _ := strconv.ParseUint(p, 10, 64)
		out = append(out, n)
	}
	return out
}

func after(a, b []uint64) bool {
	for i := range a {
		if i >= len(b) || a[i] > b[i] {
			return true
		}
		if a[i] < b[i] {
			return false
		}
	}
	return false
}

// clean turns a value into one line of text.
func clean(v value) string {
	var s string
	switch x := v.(type) {
	case []byte:
		s = string(x)
	case string:
		s = x
	case int64:
		if x != 0 {
			s = strconv.FormatInt(x, 10)
		}
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f || unicode.IsSpace(r) }), " ")
}

// Describe asks a device what it is: its description and the number of its
// maker and model.
func Describe(ctx context.Context, a Access) (descr, oid string, err error) {
	c, err := dial(ctx, &a)
	if err != nil {
		return "", "", err
	}
	defer c.close()
	d, err := c.get(mib2 + "1.1.0")
	if err != nil {
		return "", "", fmt.Errorf("it doesn't answer over SNMP: %w", err)
	}
	o, err := c.get(mib2 + "1.2.0")
	if err != nil {
		return "", "", err
	}
	if d == nil && o == nil {
		return "", "", errors.New("it answers over SNMP, but doesn't say what it is")
	}
	return clean(d), clean(o), nil
}
