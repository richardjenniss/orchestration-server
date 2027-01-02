// Package glpitest is a small stand-in for GLPI's legacy REST API.
package glpitest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Row is one entry.
type Row = map[string]any

// GLPI keeps entries in memory. It accepts the user "orch" with the password "secret".
type GLPI struct {
	mu   sync.Mutex
	rows map[string][]Row
	next int

	AppToken string
	Refuse   string // an item type that can't be added
	Unknown  string // an item type that this version doesn't have
	Logins   int
	File     []byte // the last one that was uploaded
	Version  string // for getGlpiConfig
}

func fail(w http.ResponseWriter, code int, id, text string) {
	w.WriteHeader(code)
	json.NewEncoder(w).Encode([]string{id, text})
}

// Rows returns a copy of the entries of a type.
func (g *GLPI) Rows(itemtype string) []Row {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]Row{}, g.rows[itemtype]...)
}

// Put adds an entry of its own, as somebody does in GLPI itself.
func (g *GLPI) Put(itemtype string, r Row) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.rows == nil {
		g.rows = map[string][]Row{}
	}
	r["id"] = len(g.rows[itemtype]) + 1
	g.rows[itemtype] = append(g.rows[itemtype], r)
}

// Count is the number of all entries.
func (g *GLPI) Count() (n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, l := range g.rows {
		n += len(l)
	}
	return n
}

var (
	searchRE = regexp.MustCompile(`^searchText\[(.+)\]$`)
	ownerRE  = regexp.MustCompile(`^[A-Z]`)
)

func number(v any) int { n, _ := strconv.Atoi(fmt.Sprint(v)); return n }

func (g *GLPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := strings.CutPrefix(r.URL.Path, "/apirest.php/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if g.rows == nil {
		g.rows = map[string][]Row{}
	}
	if g.AppToken != "" && r.Header.Get("App-Token") != g.AppToken {
		fail(w, 400, "ERROR_WRONG_APP_TOKEN_PARAMETER", "")
		return
	}
	if p == "initSession" {
		user, pw, given := r.BasicAuth()
		switch {
		case !given:
			fail(w, 400, "ERROR_LOGIN_PARAMETERS_MISSING", "")
		case user != "orch" || pw != "secret":
			fail(w, 401, "ERROR_GLPI_LOGIN", "")
		default:
			g.Logins++
			json.NewEncoder(w).Encode(Row{"session_token": "s1"})
		}
		return
	}
	if r.Header.Get("Session-Token") != "s1" {
		fail(w, 401, "ERROR_SESSION_TOKEN_INVALID", "")
		return
	}
	switch p {
	case "changeActiveEntities":
		var in struct {
			Entity any `json:"entities_id"`
		}
		if json.NewDecoder(r.Body).Decode(&in); in.Entity == "all" {
			fail(w, 400, "ERROR_BAD_ARRAY", "GLPI takes this for the root entity alone")
			return
		}
		w.Write([]byte("true"))
		return
	case "killSession":
		w.Write([]byte("true"))
		return
	case "getGlpiConfig":
		json.NewEncoder(w).Encode(Row{"cfg_glpi": Row{"version": g.Version}})
		return
	case "getMyEntities":
		json.NewEncoder(w).Encode(Row{"myentities": []Row{{"id": 0, "name": "Root"}, {"id": 4, "name": "Branch"}}})
		return
	}
	part := strings.Split(p, "/")
	kind := part[0]
	if kind == g.Unknown {
		fail(w, 400, "ERROR_RESOURCE_NOT_FOUND_NOR_COMMONDBTM", "")
		return
	}
	if len(part) == 1 && r.Method == "POST" {
		g.add(w, r, kind)
		return
	}
	l := g.rows[kind]
	if len(part) == 1 {
		out := []Row{}
	rows:
		for _, x := range l {
			for k, v := range r.URL.Query() {
				if m := searchRE.FindStringSubmatch(k); m != nil && !strings.Contains(strings.ToLower(fmt.Sprint(x[m[1]])), strings.ToLower(v[0])) {
					continue rows
				}
			}
			out = append(out, x)
		}
		json.NewEncoder(w).Encode(out)
		return
	}
	id, at := number(part[1]), -1
	for i, x := range l {
		if number(x["id"]) == id {
			at = i
		}
	}
	if at < 0 {
		fail(w, 404, "ERROR_ITEM_NOT_FOUND", "")
		return
	}
	switch {
	case len(part) == 3: // what belongs to an entry
		out := []Row{}
		for _, x := range g.rows[part[2]] {
			if x["itemtype"] == kind && number(x["items_id"]) == id || number(x[strings.ToLower(kind)+"s_id"]) == id {
				out = append(out, x)
			}
		}
		json.NewEncoder(w).Encode(out)
	case r.Method == "PUT":
		var in struct{ Input Row }
		json.NewDecoder(r.Body).Decode(&in)
		for k, v := range in.Input {
			l[at][k] = v
		}
		w.Write([]byte("[]"))
	case r.Method == "DELETE":
		g.rows[kind] = append(append([]Row{}, l[:at]...), l[at+1:]...)
		w.Write([]byte("[]"))
	case r.Header.Get("Accept") == "application/octet-stream":
		w.Write(g.File)
	default:
		json.NewEncoder(w).Encode(l[at])
	}
}

func (g *GLPI) add(w http.ResponseWriter, r *http.Request, kind string) {
	if !ownerRE.MatchString(kind) {
		fail(w, 400, "ERROR_RESOURCE_NOT_FOUND_NOR_COMMONDBTM", "")
		return
	}
	if kind == g.Refuse {
		fail(w, 400, "ERROR_GLPI_ADD", "You don't have permission")
		return
	}
	var in struct{ Input json.RawMessage }
	if r.MultipartForm == nil && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		json.Unmarshal([]byte(r.FormValue("uploadManifest")), &in)
		if f, _, err := r.FormFile("filename[0]"); err == nil {
			g.File, _ = io.ReadAll(f)
			var x Row
			if json.Unmarshal(in.Input, &x) == nil {
				x["mime"] = http.DetectContentType(g.File)
				in.Input, _ = json.Marshal(x)
			}
		}
	} else {
		json.NewDecoder(r.Body).Decode(&in)
	}
	one := func(x Row) Row {
		g.next++
		x["id"] = g.next
		g.rows[kind] = append(g.rows[kind], x)
		return Row{"id": g.next, "message": ""}
	}
	w.WriteHeader(201)
	var many []Row
	if json.Unmarshal(in.Input, &many) == nil {
		out := []Row{}
		for _, x := range many {
			out = append(out, one(x))
		}
		json.NewEncoder(w).Encode(out)
		return
	}
	x := Row{}
	json.Unmarshal(in.Input, &x)
	json.NewEncoder(w).Encode(one(x))
}
