package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// handleDrivers lets a client look for drivers for its devices without one.
func (s *Server) handleDrivers(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	l, err := s.searchDrivers(r.Context(), id)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, l)
}

func (s *Server) searchDrivers(ctx context.Context, id int) (l []proto.DriverFound, err error) {
	a := s.hub.get(id)
	if a == nil {
		return nil, errOffline
	}
	if a.version != Version {
		return nil, fmt.Errorf("the client still runs version %s. Restart it, so that it loads the one of this server", a.version)
	}
	ctx, t := s.events.begin(ctx, id, "Search for drivers")
	defer func() { t.end(err) }()
	// The client goes on with it when the page is closed.
	actx, cancel := context.WithTimeout(values(s.ctx, ctx), 4*time.Minute)
	defer cancel()
	b, err := a.ask(actx, proto.CmdDrivers, struct{}{})
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, &l) != nil || l == nil {
		return nil, errors.New("the client's answer can't be read")
	}
	return l, nil
}
