package agent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// sendUPS tells the server about the UPSs at this client, at once when the power fails
// and otherwise every ten seconds. The first message after a pause brings what happened
// meanwhile, because the switch may have been without power too.
func (a *Agent) sendUPS(ctx context.Context, ws *websocket.Conn) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if l := a.ups.Reports(); len(l) > 0 {
			b, _ := json.Marshal(l)
			wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgUPS, Data: b})
			cancel()
			if err != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.ups.Changed:
		}
	}
}
