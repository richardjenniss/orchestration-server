package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// qmp is QEMU's control connection.
type qmp struct {
	c    net.Conn
	mu   sync.Mutex // one command at a time
	res  chan qmpMsg
	done chan struct{} // closed when QEMU goes away
	id   uint64        // of the last command
}

type qmpMsg struct {
	Return json.RawMessage `json:"return"`
	Event  string          `json:"event"`
	Error  *struct {
		Desc string `json:"desc"`
	} `json:"error"`
	QMP  json.RawMessage `json:"QMP"`
	Data struct {
		Reason string `json:"reason"`
	} `json:"data"`
	ID uint64 `json:"id"`
}

func dialQMP(path string, onEvent func(string)) (*qmp, error) {
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return nil, err
	}
	q := &qmp{c: c, res: make(chan qmpMsg, 1), done: make(chan struct{})}
	go func() {
		defer close(q.done)
		defer c.Close()
		r := bufio.NewReaderSize(c, 64<<10)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			var m qmpMsg
			if json.Unmarshal(line, &m) != nil {
				continue
			}
			switch {
			case m.Event != "":
				onEvent(strings.TrimSpace(m.Event + " " + m.Data.Reason))
			case m.QMP != nil:
			default:
				select {
				case q.res <- m:
				case <-time.After(5 * time.Second): // nobody waits any more
				}
			}
		}
	}()
	if _, err := q.call(context.Background(), "qmp_capabilities", nil); err != nil {
		c.Close()
		return nil, err
	}
	return q, nil
}

func (q *qmp) call(ctx context.Context, cmd string, args any) (out json.RawMessage, err error) {
	if trace.On(ctx) {
		b, _ := json.Marshal(args)
		r := trace.Begin(ctx, strings.TrimSuffix("QMP "+cmd+" "+string(b), " null"))
		defer func() { r.Write(out); r.End(err) }()
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.id++
	in := map[string]any{"execute": cmd, "id": q.id}
	if args != nil {
		in["arguments"] = args
	}
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	q.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := q.c.Write(append(b, '\n')); err != nil {
		return nil, errors.New("the VM is not running")
	}
	late := time.After(20 * time.Second)
	for {
		select {
		case m := <-q.res:
			if m.ID != q.id {
				continue // QEMU sends the answers that the last connection didn't wait for to this one
			}
			if m.Error != nil {
				return nil, errors.New(m.Error.Desc)
			}
			return m.Return, nil
		case <-q.done:
			return nil, errors.New("the VM is not running")
		case <-late:
			q.c.Close() // reconnect, in case QEMU lost the command
			return nil, errors.New("QEMU did not answer")
		}
	}
}
