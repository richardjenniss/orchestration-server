package netscan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"
)

// Writer is a connection that may also change something. Everything else in
// this package only reads.
type Writer struct {
	c *client
	a Access
}

// Entry is a part of a table: the rest of its object identifier, and the value.
type Entry struct {
	Index string
	Int   int
	Bytes []byte
}

func NewWriter(ctx context.Context, a Access) (*Writer, error) {
	c, err := dial(ctx, &a)
	if err != nil {
		return nil, err
	}
	c.g.Timeout = 5 * time.Second
	return &Writer{c, a}, nil
}

func (w *Writer) Close() { w.c.close() }

func (w *Writer) Walk(ctx context.Context, oid string) ([]Entry, error) {
	w.c.g.Context = ctx
	l, err := w.c.walk(oid)
	if err != nil {
		return nil, explain(ctx, err, &w.a)
	}
	out := make([]Entry, 0, len(l))
	for _, e := range l {
		out = append(out, Entry{e.index, num(e.v), octets(e.v)})
	}
	return out, nil
}

func (w *Writer) Text(ctx context.Context, oid string) (string, error) {
	w.c.g.Context = ctx
	v, err := w.c.get(oid)
	if err != nil {
		return "", explain(ctx, err, &w.a)
	}
	return clean(v), nil
}

// Set is one value to write.
type Set struct {
	OID   string
	Int   int
	Bytes []byte // when it is no number
	Text  bool   // Bytes are text
}

// ErrRefused is wrapped when the device answered and said no.
var ErrRefused = errors.New("the device refused the change")

func (w *Writer) Set(ctx context.Context, l ...Set) error {
	w.c.g.Context = ctx
	var p []gosnmp.SnmpPDU
	for _, x := range l {
		if x.Bytes != nil {
			p = append(p, gosnmp.SnmpPDU{Name: "." + x.OID, Type: gosnmp.OctetString, Value: x.Bytes})
		} else {
			p = append(p, gosnmp.SnmpPDU{Name: "." + x.OID, Type: gosnmp.Integer, Value: x.Int})
		}
	}
	n := w.c.g.Retries
	w.c.g.Retries = 0 // a slow change must not be sent twice
	r, err := w.c.g.Set(p)
	w.c.g.Retries = n
	if err != nil {
		return explain(ctx, err, &w.a)
	}
	switch r.Error {
	case gosnmp.NoError:
		return nil
	case gosnmp.NoAccess, gosnmp.NotWritable, gosnmp.ReadOnly, gosnmp.AuthorizationError, gosnmp.NoSuchName:
		return fmt.Errorf("%w: this community or user may not write here, or the device doesn't allow changes over SNMP (%s)", ErrRefused, r.Error)
	}
	return fmt.Errorf("%w (%s)", ErrRefused, r.Error)
}

// Line is how snmpset would be called for this, without the community or user.
func (w *Writer) Line(l ...Set) string {
	s := []string{"snmpset", "-v" + w.a.Version, w.a.Address}
	for _, x := range l {
		if x.Bytes == nil {
			s = append(s, x.OID, "i", fmt.Sprint(x.Int))
		} else if x.Text {
			s = append(s, x.OID, "s", "'"+string(x.Bytes)+"'")
		} else {
			s = append(s, x.OID, "x", fmt.Sprintf("%x", x.Bytes))
		}
	}
	return strings.Join(s, " ")
}
