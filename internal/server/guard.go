package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/alerts"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A server that is dead can't raise the alarm. One client can do it instead: it
// gets finished messages, and sends them over the internet when this server
// hasn't answered for a while.

// guardFor is what the client has to know, or nil when it watches nothing.
func (s *State) guardFor(id int) *proto.Guard {
	n := s.notify()
	if n.Guard.Client == 0 || n.Guard.Client != id {
		return nil
	}
	g := &proto.Guard{After: n.Guard.Minutes * 60, DNS: slices.Clone(s.Settings.UpstreamDNS)}
	if s.Settings.DNS2 != "" {
		g.DNS = append(g.DNS, s.Settings.DNS2)
	}
	if len(g.DNS) == 0 && s.Settings.Router != "" {
		g.DNS = []string{s.Settings.Router}
	}
	e := alerts.Event{ID: "server", Kind: "server", Urgent: true}
	requests := func(what, text string) (l []proto.WebRequest) {
		e.Event, e.Text = what, text
		for _, p := range n.People {
			if n.Telegram.On && p.Chat != "" {
				l = append(l, alerts.ToTelegram(n.Telegram.Token, p.Chat, text, ""))
			} else if n.Twilio.On && p.Phone != "" {
				l = append(l, n.Twilio.account().Text(p.Phone, smsText(text, 160)))
			}
		}
		if n.Teams.On {
			l = append(l, alerts.ToTeams(n.Teams.Hook, "Orchestration Server", text))
		}
		if n.Webhook.On {
			l = append(l, alerts.ToWebhook(n.Webhook.Hook, n.Webhook.Secret, e))
		}
		return l
	}
	g.Lost = requests(tellProblem, fmt.Sprintf("URGENT: The orchestration server has not answered for %d minutes. Client %d reports this.", n.Guard.Minutes, id))
	g.Back = requests(tellOver, fmt.Sprintf("Over: The orchestration server answers again. Client %d reports this.", id))
	if len(g.Lost) == 0 {
		return nil
	}
	return g
}

// setGuards tells the clients what has changed for them.
func (s *Server) setGuards() {
	st := s.store.Get()
	for _, c := range st.Clients {
		conn := s.hub.get(c.ID)
		if conn == nil || conn.local != nil {
			continue
		}
		b, _ := json.Marshal(st.guardFor(c.ID))
		conn.homeMu.Lock()
		same := bytes.Equal(conn.guard, b) || conn.guard == nil && string(b) == "null"
		conn.homeMu.Unlock()
		if !same {
			s.sendGuard(c.ID, conn, b)
		}
	}
}

func (s *Server) sendGuard(id int, conn *agentConn, b []byte) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	err := conn.call(ctx, proto.CmdGuard, json.RawMessage(b))
	if err != nil {
		log.Printf("client %d can't watch this server: %v", id, err)
		b = []byte("null") // of an older version. It is asked again when it connects again
		if conn.gone() {
			return
		}
	}
	conn.homeMu.Lock()
	conn.guard = b
	conn.homeMu.Unlock()
}

// leaveGuards is for a server that is shut down on purpose.
func (s *Server) leaveGuards() {
	if c := s.hub.get(s.store.Get().notify().Guard.Client); c != nil && c.local == nil {
		s.sendGuard(s.store.Get().notify().Guard.Client, c, []byte("null"))
	}
}
