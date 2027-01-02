package server

import (
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestAgentScreensNeedAGroup(t *testing.T) {
	s, _ := testServer(t)
	st := &State{Clients: []*Client{{ID: 1, Windows: &WinPC{}}, {ID: 2, Windows: &WinPC{Linux: true}}, {ID: 3}}}
	s.win.m = map[sysID]*winConn{pcOf(1): {agentConn: &agentConn{}}, pcOf(2): {agentConn: &agentConn{}}}
	if k := s.screenKind(st, 1); k != "" {
		t.Error("the screen of a PC is shown without permission:", k)
	}
	st.Groups = []*Group{{ID: "g00000001", Clients: []int{1, 2}}, {ID: "g00000002", Clients: []int{1, 2}, AgentScreens: true}}
	if k := s.screenKind(st, 1); k != screenAgent {
		t.Error("allowed, but", k)
	}
	if k := s.screenKind(st, 2); k != "" {
		t.Error("Linux has no picture, but", k)
	}
	// On our own Linux it is the VM's screen that counts, for which no group is needed.
	s.hub.conns[1] = &agentConn{status: &proto.Status{VM: proto.VMStatus{State: proto.VMStopped}}}
	if k := s.screenKind(st, 1); k != "" {
		t.Error("the VM is stopped, but", k)
	}
	s.hub.conns[3] = &agentConn{status: &proto.Status{VM: proto.VMStatus{State: proto.VMPaused}}}
	if k := s.screenKind(st, 3); k != screenVM {
		t.Error("the VM is paused, but", k)
	}
}
