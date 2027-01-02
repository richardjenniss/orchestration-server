package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/nettest"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// netTests is the network test of this client, as one of its ends. It is apart from
// the other jobs because VMs and backups can go on beside it, if the administrator
// wants that.
type netTests struct {
	mu      sync.Mutex
	cur     *proto.NetTestStatus
	begin   time.Time
	cancel  context.CancelFunc
	changed func()
}

func (n *netTests) status() *proto.NetTestStatus {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cur == nil {
		return nil
	}
	s := *n.cur
	if s.Running() {
		s.Seconds = int64(time.Since(n.begin).Seconds())
	}
	return &s
}

func (n *netTests) start(t proto.StartNetTest, answers bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cur.Running() {
		return errors.New("a network test is running on this machine. Wait for it or stop it first")
	}
	ctx, cancel := context.WithCancel(context.Background())
	st := &proto.NetTestStatus{ID: t.ID, Kind: t.Kind, Answers: answers, State: proto.JobRunning, Step: "Starting"}
	if answers {
		st.Step = "Answers the test of " + t.Name
	}
	n.cur, n.begin, n.cancel = st, time.Now(), cancel
	go func() {
		defer cancel()
		var r *proto.NetResult
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("the test crashed: %v", p)
				}
			}()
			r, err = runNetTest(ctx, &t, answers, func(step string, percent float64, r *proto.NetResult) {
				n.mu.Lock()
				defer n.mu.Unlock()
				st.Step, st.Percent, st.Result = step, percent, r
			})
			return err
		}()
		n.mu.Lock()
		st.Seconds, st.Step = int64(time.Since(n.begin).Seconds()), ""
		if r != nil {
			st.Result = r
		}
		switch {
		case ctx.Err() != nil && t.Kind != proto.NetLoop: // stopping a loopback is how it ends
			st.State = proto.JobCanceled
		case err != nil:
			st.State, st.Error = proto.JobFailed, err.Error()
		default:
			st.State, st.Percent = proto.JobPassed, 100
		}
		n.mu.Unlock()
		n.changed()
	}()
	return nil
}

func runNetTest(ctx context.Context, t *proto.StartNetTest, answers bool, report func(string, float64, *proto.NetResult)) (*proto.NetResult, error) {
	if answers {
		nic, err := nettest.ByMAC(t.NIC)
		if err != nil {
			return nil, err
		}
		return nil, nettest.Answer(ctx, nic, t.Key, t.LimitMb)
	}
	switch t.Kind {
	case proto.NetLoop:
		return nettest.Loop(ctx, t, report)
	case proto.NetLink:
		return nettest.Link(ctx, t, report)
	case proto.NetPath:
		return nettest.Path(ctx, t, report)
	}
	return nettest.Run(ctx, t, report)
}

// do carries out the commands for network tests.
func (n *netTests) do(ctx context.Context, m proto.Message) error {
	if m.Name == proto.CmdNetTest || m.Name == proto.CmdNetAnswer {
		var t proto.StartNetTest
		if err := json.Unmarshal(m.Data, &t); err != nil {
			return err
		}
		if err := t.Check(); err != nil {
			return err
		}
		what := "start " + t.Kind
		if m.Name == proto.CmdNetAnswer {
			what = "answer " + t.Kind + " of " + t.Name
		}
		trace.Note(ctx, strings.Join([]string{"network test:", what, "on", t.NIC}, " "), "", nil)
		return n.start(t, m.Name == proto.CmdNetAnswer)
	}
	var in proto.NetTestID
	if err := json.Unmarshal(m.Data, &in); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cur == nil || n.cur.ID != in.ID {
		return nil // it is gone already
	}
	if m.Name == proto.CmdNetStop {
		n.cancel()
	} else if !n.cur.Running() {
		n.cur = nil
	}
	return nil
}
