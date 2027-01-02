package server

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Group is a named set of clients. A client can be in several.
type Group struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Clients []int  `json:"clients"` // in ascending order
	// AgentScreens allows pictures of the screens of its PCs that run Windows directly.
	AgentScreens bool `json:"agentScreens,omitempty"`
}

const maxGroups = 200

var groupIDRE = regexp.MustCompile(`^g[0-9a-f]{8}$`)

func (s *State) group(id string) *Group {
	for _, g := range s.Groups {
		if g.ID == id {
			return g
		}
	}
	return nil
}

// Targets says which clients something is for. Settings that are kept, such as
// a schedule, save this and ask for the clients each time, so that they follow
// when a group changes.
type Targets struct {
	Groups  []string `json:"groups"`
	Clients []int    `json:"clients"`
}

// targets lists the clients of t, each once and in the order of their numbers.
// Groups and clients that were deleted since are left out.
func (s *State) targets(t Targets) []*Client {
	var out []*Client
	if s.Host != nil && slices.Contains(t.Clients, hostID) {
		out = append(out, s.Host)
	}
	for _, c := range s.Clients {
		if slices.Contains(t.Clients, c.ID) || slices.ContainsFunc(t.Groups, func(id string) bool {
			g := s.group(id)
			return g != nil && slices.Contains(g.Clients, c.ID)
		}) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b *Client) int { return a.ID - b.ID })
	return out
}

// checkTargets is for what an administrator has just chosen.
func (s *State) checkTargets(t *Targets) error {
	for _, id := range t.Groups {
		if s.group(id) == nil {
			return errors.New("a chosen group does not exist any more")
		}
	}
	for _, id := range t.Clients {
		if s.client(id) == nil {
			return errors.New("a chosen client does not exist any more")
		}
	}
	if len(t.Groups) == 0 && len(t.Clients) == 0 {
		return errors.New("choose at least one client or group")
	}
	slices.Sort(t.Groups)
	slices.Sort(t.Clients)
	t.Groups, t.Clients = slices.Compact(t.Groups), slices.Compact(t.Clients)
	return nil
}

func (s *State) putGroup(g *Group) error {
	g.Name = strings.Join(strings.Fields(g.Name), " ")
	if g.Name == "" || utf8.RuneCountInString(g.Name) > 60 {
		return errors.New("enter a name for the group, up to 60 characters")
	}
	if slices.ContainsFunc(s.Groups, func(x *Group) bool { return x.ID != g.ID && strings.EqualFold(x.Name, g.Name) }) {
		return errors.New("another group already has that name")
	}
	slices.Sort(g.Clients)
	g.Clients = slices.Compact(g.Clients)
	for _, id := range g.Clients {
		if s.client(id) == nil {
			return errors.New("a chosen client does not exist any more")
		}
	}
	if g.Clients == nil {
		g.Clients = []int{}
	}
	if g.ID != "" {
		old := s.group(g.ID)
		if old == nil {
			return errors.New("no such group")
		}
		*old = *g
		return nil
	}
	if len(s.Groups) >= maxGroups {
		return errors.New("there are too many groups")
	}
	g.ID = "g" + randomHex(4)
	s.Groups = append(s.Groups, g)
	return nil
}

// leaveGroups is for a client that is deleted.
func (s *State) leaveGroups(client int) {
	for _, g := range s.Groups {
		g.Clients = slices.DeleteFunc(g.Clients, func(id int) bool { return id == client })
	}
}

func (s *State) checkGroups() error {
	for _, g := range s.Groups {
		if g == nil || !groupIDRE.MatchString(g.ID) || slices.ContainsFunc(g.Clients, func(id int) bool { return s.client(id) == nil }) {
			return errors.New("its list of groups is damaged")
		}
	}
	return nil
}

func (s *Server) groupRoutes(mux *http.ServeMux) {
	put := func(w http.ResponseWriter, r *http.Request) {
		var g Group
		if !readJSON(w, r, &g) {
			return
		}
		g.ID = r.PathValue("id")
		if s.save(w, func(st *State) error { return st.putGroup(&g) }) {
			s.events.add(r.Context(), 0, "Group "+g.Name+" saved", nil)
			s.menuChanged(0) // remote terminals can be for groups
			writeJSON(w, map[string]string{"id": g.ID})
		}
	}
	mux.HandleFunc("POST /api/groups", put)
	mux.HandleFunc("PUT /api/groups/{id}", put)
	mux.HandleFunc("DELETE /api/groups/{id}", func(w http.ResponseWriter, r *http.Request) {
		name := ""
		if s.save(w, func(st *State) error {
			g := st.group(r.PathValue("id"))
			if g == nil {
				return errors.New("no such group")
			}
			name = g.Name
			st.Groups = slices.DeleteFunc(st.Groups, func(x *Group) bool { return x == g })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Group "+name+" deleted", nil)
			s.menuChanged(0)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}
