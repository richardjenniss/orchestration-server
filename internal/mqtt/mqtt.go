// Package mqtt is a small client for an MQTT 3.1.1 broker. It keeps one
// connection, connects again by itself, and subscribes again when it does.
package mqtt

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	pktConnect, pktConnAck, pktPublish, pktPubAck = 1, 2, 3, 4
	pktSubscribe, pktUnsubscribe                  = 8, 10
	pktPingReq, pktDisconnect                     = 12, 14

	maxPacket   = 8 << 20 // the list of devices of Zigbee2MQTT can have hundreds of kilobytes
	keepAlive   = 30 * time.Second
	writeWait   = 10 * time.Second
	connectWait = 15 * time.Second
)

// ErrOffline is the answer while there is no connection.
var ErrOffline = errors.New("the MQTT broker is not connected")

// Options say where the broker is and who signs in.
type Options struct {
	Addr     string // host:port
	User     string
	Password string
	ID       string // of this client, one connection each
	// CA signed the broker's certificate. With Plain, there is no encryption.
	CA         []byte
	ServerName string // in the certificate, if it isn't the host in Addr
	Plain      bool
	// The broker publishes the will, retained, when this client is gone.
	WillTopic string
	Will      []byte
}

// Handler gets each message. It must be quick, because the next one waits for it.
// retained is set for what the broker had kept from before.
type Handler func(topic string, payload []byte, retained bool)

// Client is one lasting connection. Run does the work.
type Client struct {
	opts func() (Options, error)
	// Changed is told when the connection is there, and the error when it isn't.
	Changed func(error)

	mu   sync.Mutex
	subs []*sub
	conn *session
}

type sub struct {
	filter string
	f      Handler
}

// New asks opts before each connection, because the broker can move or get another
// password. An error says why there is no broker now.
func New(opts func() (Options, error)) *Client { return &Client{opts: opts} }

// CheckTopic is for a topic or, with filter, for a pattern with + and #.
func CheckTopic(t string, filter bool) error {
	if t == "" || len(t) > 1024 || strings.ContainsRune(t, 0) || strings.ToValidUTF8(t, "") != t {
		return errors.New("the topic is empty, too long or has characters that are not allowed")
	}
	if !filter {
		if strings.ContainsAny(t, "+#") {
			return errors.New("a topic can't contain + or #")
		}
		return nil
	}
	l := strings.Split(t, "/")
	for i, p := range l {
		if strings.Contains(p, "#") && (p != "#" || i != len(l)-1) || strings.Contains(p, "+") && p != "+" {
			return errors.New("in a topic, + stands for one whole part, and # only at the end for all the rest")
		}
	}
	return nil
}

// Match says whether a topic fits a filter.
func Match(filter, topic string) bool {
	if strings.HasPrefix(topic, "$") && !strings.HasPrefix(filter, "$") {
		return false
	}
	f, t := strings.Split(filter, "/"), strings.Split(topic, "/")
	for i, p := range f {
		if p == "#" {
			return true
		}
		if i >= len(t) || p != "+" && p != t[i] {
			return false
		}
	}
	return len(f) == len(t)
}

// Subscribe asks for all messages of a filter, now and after each new connection.
// The function it returns ends that.
func (c *Client) Subscribe(filter string, f Handler) (stop func(), err error) {
	if err := CheckTopic(filter, true); err != nil {
		return nil, err
	}
	x := &sub{filter, f}
	c.mu.Lock()
	c.subs = append(c.subs, x)
	conn := c.conn
	c.mu.Unlock()
	if conn != nil { // also when the filter is there already: the broker sends again what it has kept
		conn.subscribe(filter)
	}
	return func() {
		c.mu.Lock()
		c.subs = slices.DeleteFunc(c.subs, func(y *sub) bool { return y == x })
		still := slices.ContainsFunc(c.subs, func(y *sub) bool { return y.filter == filter })
		conn := c.conn
		c.mu.Unlock()
		if !still && conn != nil {
			conn.write(packet(pktUnsubscribe<<4|2, str(conn.nextID(), filter)))
		}
	}, nil
}

// Publish sends a message and waits until the broker has it.
func (c *Client) Publish(ctx context.Context, topic string, payload []byte, retain bool) error {
	if err := CheckTopic(topic, false); err != nil {
		return err
	}
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return ErrOffline
	}
	return conn.publish(ctx, topic, payload, retain)
}

// Connected says whether the broker is there.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

// Try signs in once, to see whether that works.
func Try(ctx context.Context, o Options) error {
	s, err := dial(ctx, o)
	if err != nil {
		return err
	}
	s.close()
	return nil
}

// Run keeps the connection until ctx ends.
func (c *Client) Run(ctx context.Context) {
	wait := time.Second
	for ctx.Err() == nil {
		o, err := c.opts()
		if err != nil {
			wait = 5 * time.Second // somebody is setting it up
		} else if s, e := dial(ctx, o); e != nil {
			err = e
		} else {
			wait = time.Second
			err = c.serve(ctx, s)
		}
		if ctx.Err() != nil {
			return
		}
		if c.Changed != nil {
			c.Changed(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

func (c *Client) serve(ctx context.Context, s *session) error {
	c.mu.Lock()
	c.conn = s
	filters := map[string]bool{}
	for _, x := range c.subs {
		filters[x.filter] = true
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.conn = nil
		c.mu.Unlock()
		s.fail()
	}()
	stop := context.AfterFunc(ctx, s.close)
	defer stop()
	for f := range filters {
		s.subscribe(f)
	}
	if c.Changed != nil {
		c.Changed(nil)
	}
	return s.read(func(topic string, payload []byte, retained bool) {
		c.mu.Lock()
		l := slices.Clone(c.subs)
		c.mu.Unlock()
		for _, x := range l {
			if Match(x.filter, topic) {
				x.f(topic, payload, retained)
			}
		}
	})
}

// session is one connection.
type session struct {
	net.Conn
	r    *bufio.Reader
	done chan struct{}

	wmu sync.Mutex

	mu   sync.Mutex
	id   uint16
	acks map[uint16]chan error
}

func dial(ctx context.Context, o Options) (*session, error) {
	ctx, cancel := context.WithTimeout(ctx, connectWait)
	defer cancel()
	host, _, err := net.SplitHostPort(o.Addr)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", o.Addr)
	if err != nil {
		return nil, fmt.Errorf("the MQTT broker at %s does not answer: %w", o.Addr, err)
	}
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	if !o.Plain {
		tc := &tls.Config{ServerName: cmp.Or(o.ServerName, host), MinVersion: tls.VersionTLS12}
		if len(o.CA) > 0 {
			tc.RootCAs = x509.NewCertPool()
			if !tc.RootCAs.AppendCertsFromPEM(o.CA) {
				conn.Close()
				return nil, errors.New("the certificate of the authority is damaged")
			}
		}
		t := tls.Client(conn, tc)
		if err := t.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("the encrypted connection to the MQTT broker failed: %w", err)
		}
		conn = t
	}
	s := &session{Conn: conn, r: bufio.NewReader(conn), done: make(chan struct{}), acks: map[uint16]chan error{}}
	flags := byte(2) // a clean session
	body := binary.BigEndian.AppendUint16(nil, uint16(keepAlive/time.Second))
	body = str(body, o.ID)
	if o.WillTopic != "" {
		flags |= 1<<2 | 1<<3 | 1<<5
		body = str(str(body, o.WillTopic), string(o.Will))
	}
	if o.User != "" {
		flags |= 1 << 7
		body = str(body, o.User)
		if o.Password != "" {
			flags |= 1 << 6
			body = str(body, o.Password)
		}
	}
	head := append(str(nil, "MQTT"), 4, flags)
	if err := s.write(packet(pktConnect<<4, append(head, body...))); err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(deadline) // write has changed it
	kind, b, err := s.packet()
	if err != nil || kind>>4 != pktConnAck || len(b) != 2 {
		conn.Close()
		return nil, errors.New("the other side doesn't speak MQTT, or it closed the connection")
	}
	if b[1] != 0 {
		conn.Close()
		switch b[1] {
		case 4, 5:
			return nil, errors.New("the MQTT broker refused the user or password")
		}
		return nil, fmt.Errorf("the MQTT broker refused the connection with the code %d", b[1])
	}
	conn.SetDeadline(time.Time{})
	return s, nil
}

func (s *session) close() {
	s.write([]byte{pktDisconnect << 4, 0})
	s.Close()
}

// fail ends everything that waits for an answer.
func (s *session) fail() {
	s.Close()
	close(s.done)
}

func (s *session) write(b []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.SetWriteDeadline(time.Now().Add(writeWait))
	_, err := s.Write(b)
	if err != nil {
		s.Close()
	}
	return err
}

func (s *session) newID() uint16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.id++; s.id != 0 && s.acks[s.id] == nil {
			return s.id
		}
	}
}

func (s *session) nextID() []byte { return binary.BigEndian.AppendUint16(nil, s.newID()) }

func (s *session) subscribe(filter string) {
	s.write(packet(pktSubscribe<<4|2, append(str(s.nextID(), filter), 1)))
}

func (s *session) publish(ctx context.Context, topic string, payload []byte, retain bool) error {
	id, ch := s.newID(), make(chan error, 1)
	s.mu.Lock()
	s.acks[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.acks, id)
		s.mu.Unlock()
	}()
	head := byte(pktPublish<<4 | 1<<1)
	if retain {
		head |= 1
	}
	b := binary.BigEndian.AppendUint16(str(nil, topic), id)
	if err := s.write(packet(head, append(b, payload...))); err != nil {
		return ErrOffline
	}
	select {
	case err := <-ch:
		return err
	case <-s.done:
		return ErrOffline
	case <-ctx.Done():
		return errors.New("the MQTT broker did not confirm the message in time")
	}
}

func (s *session) packet() (kind byte, body []byte, err error) {
	if kind, err = s.r.ReadByte(); err != nil {
		return 0, nil, err
	}
	n, shift := 0, 0
	for {
		b, err := s.r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		n |= int(b&0x7f) << shift
		if b&0x80 == 0 {
			break
		}
		if shift += 7; shift > 21 {
			return 0, nil, errors.New("the MQTT broker sent a damaged packet")
		}
	}
	if n > maxPacket {
		return 0, nil, errors.New("the MQTT broker sent a message that is too long")
	}
	body = make([]byte, n)
	_, err = io.ReadFull(s.r, body)
	return kind, body, err
}

// read passes on messages until the connection ends.
func (s *session) read(f Handler) error {
	go func() {
		t := time.NewTicker(keepAlive / 2)
		defer t.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-t.C:
				s.write([]byte{pktPingReq << 4, 0})
			}
		}
	}()
	bad := errors.New("the MQTT broker sent a damaged packet")
	for {
		s.SetReadDeadline(time.Now().Add(keepAlive * 3 / 2)) // an answer to each ping comes in between
		kind, b, err := s.packet()
		if err != nil {
			return fmt.Errorf("the connection to the MQTT broker ended: %w", err)
		}
		switch kind >> 4 {
		case pktPublish:
			if len(b) < 2 || len(b) < 2+int(binary.BigEndian.Uint16(b)) {
				return bad
			}
			n := 2 + int(binary.BigEndian.Uint16(b))
			topic, rest := string(b[2:n]), b[n:]
			if qos := kind >> 1 & 3; qos > 0 {
				if len(rest) < 2 || qos > 1 { // we only ask for 1
					return bad
				}
				s.write(packet(pktPubAck<<4, rest[:2]))
				rest = rest[2:]
			}
			f(topic, rest, kind&1 != 0)
		case pktPubAck:
			if len(b) < 2 {
				return bad
			}
			s.mu.Lock()
			if ch := s.acks[binary.BigEndian.Uint16(b)]; ch != nil {
				select {
				case ch <- nil:
				default:
				}
			}
			s.mu.Unlock()
		}
	}
}

func packet(head byte, body []byte) []byte {
	out := []byte{head}
	for n := len(body); ; {
		b := byte(n & 0x7f)
		if n >>= 7; n > 0 {
			out = append(out, b|0x80)
			continue
		}
		return append(append(out, b), body...)
	}
}

func str(b []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint16(b, uint16(len(s))), s...)
}
