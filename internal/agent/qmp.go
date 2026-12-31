package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"time"
)

// qmp is QEMU's control connection.
type qmp struct {
	c    net.Conn
	mu   sync.Mutex // one command at a time
	res  chan qmpMsg
	done chan struct{} // closed when QEMU goes away
}

type qmpMsg struct {
	Return json.RawMessage `json:"return"`
	Event  string          `json:"event"`
	Error  *struct {
		Desc string `json:"desc"`
	} `json:"error"`
	QMP json.RawMessage `json:"QMP"`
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
				onEvent(m.Event)
			case m.QMP != nil:
			default:
				select {
				case q.res <- m:
				case <-time.After(5 * time.Second): // nobody waits any more
				}
			}
		}
	}()
	if _, err := q.call("qmp_capabilities", nil); err != nil {
		c.Close()
		return nil, err
	}
	return q, nil
}

func (q *qmp) call(cmd string, args any) (json.RawMessage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	in := map[string]any{"execute": cmd}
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
	select {
	case m := <-q.res:
		if m.Error != nil {
			return nil, errors.New(m.Error.Desc)
		}
		return m.Return, nil
	case <-q.done:
		return nil, errors.New("the VM is not running")
	case <-time.After(20 * time.Second):
		q.c.Close() // answers would no longer match questions: reconnect
		return nil, errors.New("QEMU did not answer")
	}
}
