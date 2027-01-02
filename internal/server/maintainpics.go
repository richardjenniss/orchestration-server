package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/photo"
)

// Pictures in the logbook, such as of a gauge. They stay on this server, and the ticket
// gets a copy. Each one comes in a request of its own after the form was saved.

const maxEntryPictures = 20

// LogPicture is a file in the folder pictures of the logbook, with the ID of the entry in front.
type LogPicture struct {
	File string `json:"file"`
	What string `json:"what,omitempty"`
	By   string `json:"by"`
}

var logPictureRE = regexp.MustCompile(`^[0-9a-f]{16}-[0-9a-f]{8}\.jpg$`)

func (l *logbook) picture(name string) ([]byte, error) {
	if !logPictureRE.MatchString(name) {
		return nil, errors.New("no such picture")
	}
	return os.ReadFile(filepath.Join(l.dir, "pictures", name))
}

func (s *Server) addLogPicture(entry, by, account, what, key string, b []byte, mayAll bool) (*LogEntry, error) {
	s.maint.save.Lock()
	defer s.maint.save.Unlock()
	old := s.maint.log.get(entry)
	if old == nil {
		return nil, errors.New("that entry does not exist")
	}
	if !mayAll && old.Account != account {
		return nil, errors.New("you can only add pictures to what you entered yourself")
	}
	p := LogPicture{File: entry + "-" + key + ".jpg", What: what, By: by}
	if !logPictureRE.MatchString(p.File) {
		return nil, errors.New("the picture has no valid number")
	}
	if slices.ContainsFunc(old.Pictures, func(x LogPicture) bool { return x.File == p.File }) {
		return old, nil // it was sent twice
	}
	if len(old.Pictures) >= maxEntryPictures {
		return nil, fmt.Errorf("an entry can have up to %d pictures", maxEntryPictures)
	}
	dir := filepath.Join(s.maint.log.dir, "pictures")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := writeAtomic(filepath.Join(dir, p.File), b, 0o600); err != nil {
		return nil, fmt.Errorf("the picture could not be saved: %w", err)
	}
	x := *old
	x.Pictures = append(slices.Clone(old.Pictures), p)
	if err := s.maint.log.put(&x); err != nil {
		return nil, err
	}
	if x.Ticket != 0 {
		s.addLogTodo(&logTodo{Ticket: x.Ticket, Picture: p.File, Text: what})
	}
	return &x, nil
}

func (s *Server) ticketPicture(ctx context.Context, c *glpi.Client, x *logTodo) error {
	b, err := s.maint.log.picture(x.Picture)
	if err != nil {
		return nil // nothing to send any more
	}
	name := cmp.Or(x.Text, "Picture")
	if id, _, _ := strings.Cut(x.Picture, "-"); s.maint.log.get(id) != nil {
		e := s.maint.log.get(id)
		if q := s.store.Get().equipment(e.Equipment); q != nil {
			name = q.Name + ", " + strings.ToLower(name)
		}
	}
	return c.TicketPicture(ctx, x.Ticket, name, x.Picture, b)
}

func (s *Server) logPictureRoutes(mux *http.ServeMux) {
	// The browser names each picture with key, so that sending it twice does no harm.
	mux.HandleFunc("POST /api/maintenance/entries/{id}/pictures", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		what := clip(strings.Join(strings.Fields(q.Get("what")), " "), 60)
		who, user, err := s.person(r, q.Get("by"))
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		b, ok := readPicture(w, r)
		if !ok {
			return
		}
		x, err := s.addLogPicture(r.PathValue("id"), who, user, what, q.Get("key"), b, !s.auth.account(r).Technician)
		s.answerEntry(w, r, "Add a picture to the logbook", x, err)
	})
	mux.HandleFunc("GET /api/maintenance/pictures/{name}", func(w http.ResponseWriter, r *http.Request) {
		b, err := s.maint.log.picture(r.PathValue("name"))
		if err == nil && r.URL.Query().Has("small") {
			b, err = photo.Thumb(b, thumbSide)
		}
		if err != nil {
			httpError(w, http.StatusNotFound, errors.New("that picture is not there any more"))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	})
}
