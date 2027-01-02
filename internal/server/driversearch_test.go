package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestSearchDrivers(t *testing.T) {
	s, ts := testServer(t)
	s.store.Update(func(st *State) error { reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), ""); return nil })
	if w := do(t, s.api(), "POST", "/api/clients/100/drivers", ""); w.Code != 409 {
		t.Error("without the client: ", w.Code)
	}
	pc := connectClient(t, s, ts.URL, false, false)
	s.hub.get(100).version = "v0"
	if w := do(t, s.api(), "POST", "/api/clients/100/drivers", ""); w.Code != 409 || !strings.Contains(w.Body.String(), "Restart it") {
		t.Error("an older client: ", w.Code, w.Body)
	}
	s.hub.get(100).version = Version
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var m proto.Message
		for m.Name != proto.CmdDrivers {
			if wsjson.Read(ctx, pc.ws, &m) != nil {
				return
			}
		}
		b, _ := json.Marshal([]proto.DriverFound{{Name: "AX200", State: proto.DriverLeft, Driver: "iwlwifi"}})
		wsjson.Write(ctx, pc.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Data: b})
	}()
	if w := do(t, s.api(), "POST", "/api/clients/100/drivers", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"driver":"iwlwifi"`) {
		t.Error(w.Code, w.Body)
	}
	if !strings.Contains(s.lastTasks(taskQuery{Client: 100, Limit: 5}), "Search for drivers") {
		t.Error("it is not in the task list")
	}
	if readOnlyRoute(httptest.NewRequest("POST", "/api/clients/100/drivers", nil)) {
		t.Error("an account that may only look can load drivers")
	}
}
