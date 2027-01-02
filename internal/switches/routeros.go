package switches

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The API of RouterOS: sentences of words, each with its length in front. It
// answers a command with any number of !re, and !done or !trap in the end.

type rosConn struct {
	c net.Conn
	r *bufio.Reader
}

type rosRow map[string]string

// rosError is an answer that says no.
type rosError struct{ msg string }

func (e *rosError) Error() string { return "the router answered: " + e.msg }

const rosWord = 1 << 20 // longer words never come

func writeWord(b []byte, w string) []byte {
	switch n := len(w); {
	case n < 0x80:
		b = append(b, byte(n))
	case n < 0x4000:
		b = append(b, byte(n>>8)|0x80, byte(n))
	case n < 0x200000:
		b = append(b, byte(n>>16)|0xC0, byte(n>>8), byte(n))
	default:
		b = append(b, byte(n>>24)|0xE0, byte(n>>16), byte(n>>8), byte(n))
	}
	return append(b, w...)
}

func (c *rosConn) word() (string, error) {
	b, err := c.r.ReadByte()
	if err != nil {
		return "", err
	}
	n, more := int(b), 0
	switch {
	case b&0x80 == 0:
	case b&0xC0 == 0x80:
		n, more = int(b&0x3F), 1
	case b&0xE0 == 0xC0:
		n, more = int(b&0x1F), 2
	case b&0xF0 == 0xE0:
		n, more = int(b&0x0F), 3
	default:
		n, more = 0, 4
	}
	for range more {
		x, err := c.r.ReadByte()
		if err != nil {
			return "", err
		}
		n = n<<8 | int(x)
	}
	if n > rosWord {
		return "", errors.New("the answer makes no sense. Is this the port of the API?")
	}
	p := make([]byte, n)
	_, err = io.ReadFull(c.r, p)
	return string(p), err
}

// call sends one command. Words look like "=name=value".
func (c *rosConn) call(ctx context.Context, words ...string) ([]rosRow, error) {
	until := time.Now().Add(20 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(until) {
		until = d
	}
	c.c.SetDeadline(until)
	defer context.AfterFunc(ctx, func() { c.c.SetDeadline(time.Unix(1, 0)) })()
	var b []byte
	for _, w := range words {
		b = writeWord(b, w)
	}
	if _, err := c.c.Write(append(b, 0)); err != nil {
		return nil, err
	}
	var rows []rosRow
	var trap error
	for {
		kind, row := "", rosRow{}
		for {
			w, err := c.word()
			if err != nil {
				return nil, err
			}
			if w == "" {
				break
			}
			if kind == "" {
				kind = w
			} else if kind == "!fatal" {
				row["message"] = w
			} else if k, v, ok := strings.Cut(strings.TrimPrefix(w, "="), "="); ok && w[0] == '=' {
				row[k] = v
			}
		}
		switch kind {
		case "!re":
			rows = append(rows, row)
		case "!trap":
			trap = &rosError{row["message"]}
		case "!fatal":
			return nil, &rosError{row["message"]}
		case "!done":
			if trap != nil {
				return nil, trap
			}
			if len(row) > 0 {
				rows = append(rows, row)
			}
			return rows, nil
		}
	}
}

// do is a call that changes something, so it is recorded the way it would be
// typed on the router.
func (c *rosConn) do(ctx context.Context, words ...string) ([]rosRow, error) {
	line := strings.ReplaceAll(words[0], "/", " ")
	for _, w := range words[1:] {
		k, v, _ := strings.Cut(strings.TrimPrefix(w, "="), "=")
		switch {
		case k == ".id" || k == "numbers":
			line += " " + v
		case strings.ContainsAny(v, " ;\"$"):
			line += " " + k + "=" + strconv.Quote(v)
		default:
			line += " " + k + "=" + v
		}
	}
	r, err := c.call(ctx, words...)
	trace.Note(ctx, "/"+strings.TrimSpace(line), "", err)
	return r, err
}

func dialROS(ctx context.Context, l *Login, cert *string) (*rosConn, error) {
	addr := net.JoinHostPort(l.Address, strconv.Itoa(l.Port))
	d := net.Dialer{Timeout: 8 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	service := "api-ssl"
	if l.Plain {
		service = "api"
	}
	if err != nil {
		return nil, fmt.Errorf("the router doesn't answer at %s. Check its address, and that the service %s is on (IP > Services) and allows this server", addr, service)
	}
	if !l.Plain {
		t := tls.Client(c, pinned(l.Cert, cert))
		hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := t.HandshakeContext(hctx)
		cancel()
		if err != nil {
			c.Close()
			if errors.Is(err, errCert) {
				return nil, err
			}
			return nil, errors.New("no encrypted connection: the service api-ssl of the router has no certificate yet. Make one on the router (System > Certificates) and choose it for api-ssl under IP > Services, or allow the connection without encryption here")
		}
		c = t
	}
	r := &rosConn{c, bufio.NewReader(c)}
	if _, err := r.call(ctx, "/login", "=name="+l.User, "=password="+l.Password); err != nil {
		c.Close()
		var e *rosError
		if errors.As(err, &e) {
			if strings.Contains(e.msg, "invalid user") || strings.Contains(e.msg, "cannot log in") {
				return nil, errors.New("the router rejected the user name or password. The user also needs the right \"api\"")
			}
			return nil, err
		}
		return nil, fmt.Errorf("the router ended the connection: %w", err)
	}
	return r, nil
}
