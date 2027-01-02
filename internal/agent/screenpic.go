package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/thumb"
)

// screenPicture takes a small picture of the VM's screen, for the page that
// shows all clients.
func (a *Agent) screenPicture(data json.RawMessage) (json.RawMessage, error) {
	var in proto.ScreenRequest
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	if in.Own {
		front, v := a.onMonitor()
		if front == "text" || front == "rdp" {
			p, err := a.textPicture(front, in.Width)
			if err != nil {
				return nil, err
			}
			return json.Marshal(p)
		}
		if v != nil {
			in.VM = &v.vmID
		}
	}
	v := a.vms.first
	if in.VM != nil {
		var err error
		if v, err = a.vms.get(*in.VM); err != nil {
			return nil, err
		}
	} else if l := a.vms.running(); len(l) > 0 {
		if v = a.vms.onMonitor(); v == nil {
			v = l[0]
		}
	}
	v.picMu.Lock() // all of them use the same file
	defer v.picMu.Unlock()
	if u := v.status().Unlock; u != nil && u.State == proto.UnlockTyping {
		return json.Marshal(proto.ScreenPicture{Note: "The BitLocker key is being typed"}) // the digits are on the screen
	}
	q, err := v.conn()
	if err != nil && in.VM != nil {
		return nil, err
	}
	if err != nil {
		p, err := a.ct.picture(in.Width)
		if err != nil {
			return nil, err
		}
		return json.Marshal(p)
	}
	if v.status().Config.OnlyCard() {
		return json.Marshal(proto.ScreenPicture{Note: "The picture is only on the VM's graphics card"})
	}
	f := v.file("tile.ppm")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(f)
	if _, err := q.call(context.Background(), "screendump", obj{"filename": f}); err != nil {
		return nil, err
	}
	if u := v.status().Unlock; u != nil && u.State == proto.UnlockTyping {
		return json.Marshal(proto.ScreenPicture{Note: "The BitLocker key is being typed"}) // it began meanwhile
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return nil, err
	}
	pix, w, h, err := thumb.PPM(b)
	if err != nil {
		return nil, errors.New("the VM's screen could not be read")
	}
	img, err := thumb.Scale(pix, w, h, in.Width)
	if err != nil {
		return nil, err
	}
	if b, err = thumb.JPEG(img); err != nil {
		return nil, err
	}
	return json.Marshal(proto.ScreenPicture{JPEG: b})
}
