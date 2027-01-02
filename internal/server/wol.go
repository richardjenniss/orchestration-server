package server

import "net/http"

func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	how, err := s.wake(r.Context(), s.store.Get().client(id))
	s.events.add(r.Context(), id, wakeWord(how), err)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
