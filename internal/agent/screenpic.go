package agent

import (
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
	a.vm.picMu.Lock() // all of them use the same file
	defer a.vm.picMu.Unlock()
	if u := a.vm.status().Unlock; u != nil && u.State == proto.UnlockTyping {
		return json.Marshal(proto.ScreenPicture{Note: "The BitLocker key is being typed"}) // the digits are on the screen
	}
	q, err := a.vm.conn()
	if err != nil {
		if p, cerr := a.ct.picture(in.Width); cerr == nil {
			return json.Marshal(p)
		}
		return nil, err
	}
	f := a.vm.file("tile.ppm")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(f)
	if _, err := q.call("screendump", obj{"filename": f}); err != nil {
		return nil, err
	}
	if u := a.vm.status().Unlock; u != nil && u.State == proto.UnlockTyping {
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
