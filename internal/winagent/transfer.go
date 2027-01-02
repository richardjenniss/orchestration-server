package winagent

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/richardjenniss/orchestration-server/internal/files"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Files are read and written by a copy of this program that has only the
// rights of the person who is signed in. So they belong to that person, and
// the administrator reaches nothing there that the person could not.

const filesArg = "files"

// openFiles connects that copy with the server, for one request.
func (a *Agent) openFiles(ctx context.Context, addr string, m *proto.Message) error {
	var in proto.FilesOpen
	if err := json.Unmarshal(m.Data, &in); err != nil {
		return err
	}
	local, err := a.m.files()
	if err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, "wss://"+addr+"/agent/tunnel?id="+url.QueryEscape(in.Tunnel), &websocket.DialOptions{HTTPClient: a.http})
	if err != nil {
		local.Close()
		return err
	}
	ws.SetReadLimit(-1)
	c := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	go func() {
		done := make(chan struct{}, 2)
		cp := func(to io.Writer, from io.Reader) { io.Copy(to, from); done <- struct{}{} }
		go cp(c, local)
		go cp(local, c)
		<-done
		c.Close()
		local.Close()
		<-done
	}()
	return nil
}

// stdio is the connection as the copy sees it.
type stdio struct {
	io.Reader
	io.Writer
}

type shellWindow struct {
	HWND       int64
	Name, Path string
}

// openFolder picks the folder that a window shows. With several tabs, the
// title of the window tells which one is in front.
func openFolder(l []shellWindow, hwnd int64, title string) *files.Place {
	var found []shellWindow
	for _, w := range l {
		if w.HWND == hwnd && wholePath(w.Path) { // not This PC, a phone or the like
			found = append(found, w)
		}
	}
	tabs := 0
	for _, w := range l {
		if w.HWND == hwnd {
			tabs++
		}
	}
	if tabs > 1 {
		var front []shellWindow
		for _, w := range found {
			if w.Name != "" && (title == w.Name || strings.HasPrefix(title, w.Name+" ")) {
				front = append(front, w)
			}
		}
		found = front
	}
	if len(found) == 0 {
		return nil
	}
	for _, w := range found[1:] {
		if !strings.EqualFold(w.Path, found[0].Path) {
			return nil
		}
	}
	name := found[0].Path[strings.LastIndexByte(found[0].Path, '\\')+1:]
	if name == "" { // the top of a drive
		name = found[0].Path
	}
	return &files.Place{Name: name, Path: found[0].Path}
}

// wholePath tells folders from things like "::{20D04FE0-...}", which is This PC.
func wholePath(p string) bool {
	return len(p) > 2 && (p[1:3] == `:\` || p[:2] == `\\`)
}
