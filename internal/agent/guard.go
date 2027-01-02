package agent

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/alerts"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// watch raises the alarm when the server is gone, if the server has asked for
// that. Nothing of it is kept over a restart of the client.
type watch struct {
	mu     sync.Mutex
	orders *proto.Guard
	gone   time.Time // since when the server is gone. Zero: it is there
	raised bool
	todo   []proto.WebRequest // messages that wait
}

func (g *watch) set(data json.RawMessage) error {
	var o *proto.Guard
	if err := json.Unmarshal(data, &o); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.orders = o
	if o == nil {
		g.raised, g.todo = false, nil
	}
	return nil
}

func (g *watch) seen(there bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !there {
		g.gone = time.Now()
		return
	}
	if g.gone = (time.Time{}); g.raised && g.orders != nil {
		g.todo = g.orders.Back // also in place of what could not be sent
	}
	g.raised = false
}

// next are the messages to send now.
func (g *watch) next(now time.Time) ([]proto.WebRequest, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.orders == nil {
		return nil, nil
	}
	if !g.raised && !g.gone.IsZero() && now.Sub(g.gone) >= time.Duration(g.orders.After)*time.Second {
		g.raised, g.todo = true, g.orders.Lost
	}
	return g.todo, g.orders.DNS
}

// sent keeps what failed for the next time, unless there is something newer.
func (g *watch) sent(was, failed []proto.WebRequest) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.todo) == len(was) && len(was) > 0 && &g.todo[0] == &was[0] {
		g.todo = failed
	}
}

func (g *watch) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		l, dns := g.next(time.Now())
		if len(l) == 0 {
			continue
		}
		c := alerts.NewClient(dns)
		var failed []proto.WebRequest
		for _, r := range l {
			if err := alerts.Send(ctx, c, r); err != nil {
				log.Print("alarm: ", err)
				failed = append(failed, r)
			}
		}
		c.CloseIdleConnections()
		g.sent(l, failed)
	}
}
