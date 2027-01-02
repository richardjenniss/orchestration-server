package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/photo"
)

// Pictures of assets are taken with a phone and attached to the asset in GLPI.
// They stay there only, this server keeps none.

const (
	shownPictures = 6   // of those that GLPI has already
	thumbSide     = 480 // dots
)

// readPicture takes a picture from the body of a request and cleans it, see
// photo.Clean. Whoever wants pictures for something else can use it too. It
// answers the request on failure.
func readPicture(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, photo.MaxUpload))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			err = fmt.Errorf("the picture is larger than %d MB", photo.MaxUpload>>20)
		}
		httpError(w, http.StatusBadRequest, err)
		return nil, false
	}
	if b, err = photo.Clean(b); err != nil {
		httpError(w, http.StatusBadRequest, err)
		return nil, false
	}
	return b, true
}

// pictureItem reads which entry of GLPI is meant from the address.
func pictureItem(r *http.Request) glpi.Item {
	id, _ := strconv.Atoi(r.FormValue("id"))
	return glpi.Item{Type: r.FormValue("type"), ID: id}
}

// pageOf is the address of this server as the browser has it, because other
// devices get here by the same one. At the server's own screen that is no use.
func (s *Server) pageOf(r *http.Request) string {
	host := r.Host
	name, _, err := net.SplitHostPort(host)
	if err != nil {
		name = host
	}
	if onServer(r) || isLocal(r) || name == "localhost" || net.ParseIP(name).IsLoopback() || !pageRE.MatchString(host) {
		host = s.store.Get().Settings.IP()
	}
	return "https://" + host + "/"
}

var (
	pageRE = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)
	fileRE = regexp.MustCompile(`[^A-Za-z0-9-]+`)
)

func (s *Server) pictureRoutes(mux *http.ServeMux) {
	// find says which asset of GLPI a machine is, and how a phone gets to it.
	mux.HandleFunc("POST /api/pictures/find", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Client *int   `json:"client"` // 0 for this server
			Device string `json:"device"`
			glpi.Item
		}
		if !readJSON(w, r, &in) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		var a *glpi.Asset
		if in.Type == "" {
			var clients []int
			var devices []string
			kind := "Computer"
			if in.Client != nil {
				clients = []int{*in.Client}
			} else {
				devices, kind = []string{in.Device}, "NetworkEquipment"
			}
			found, missing, err := s.findAssets(ctx, clients, devices)
			if err != nil {
				httpError(w, http.StatusBadGateway, err)
				return
			}
			if len(missing) > 0 {
				writeJSON(w, map[string]any{"asset": nil, "name": missing[0].Name})
				return
			}
			a = &glpi.Asset{Item: glpi.Item{Type: kind, ID: found[0].id}, Name: found[0].Name, URL: found[0].page}
		} else if err := s.withGLPI(ctx, func(c *glpi.Client) (err error) {
			a, err = c.FindAsset(ctx, in.Item)
			return err
		}); err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		page := fmt.Sprintf("%s#picture/%s/%d", s.pageOf(r), a.Type, a.ID)
		out := map[string]any{"asset": a, "name": a.Name, "page": page}
		if b, err := qrcode.Encode(page, qrcode.Medium, 264); err == nil {
			out["code"] = "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /api/pictures", func(w http.ResponseWriter, r *http.Request) {
		type picture struct {
			ID    int    `json:"id"`
			Name  string `json:"name"`
			Note  string `json:"note"`
			URL   string `json:"url"`
			Image string `json:"image"`
		}
		l, more := []picture{}, 0
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		err := s.withGLPI(ctx, func(c *glpi.Client) error {
			a, err := c.FindAsset(ctx, pictureItem(r))
			if err != nil {
				return err
			}
			got, n, err := c.Pictures(ctx, a, shownPictures)
			more = n
			for _, x := range got {
				if b, err := photo.Thumb(x.File, thumbSide); err == nil {
					l = append(l, picture{x.ID, x.Name, x.Comment, x.URL, "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(b)})
				}
			}
			return err
		})
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, map[string]any{"pictures": l, "more": more})
	})
	// One picture comes with each request, so that a bad connection costs only that one.
	mux.HandleFunc("POST /api/pictures", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		what, note := strings.TrimSpace(q.Get("what")), strings.TrimSpace(q.Get("note"))
		if len(what) > 60 || len(note) > 2000 {
			httpError(w, http.StatusBadRequest, errors.New("that text is too long"))
			return
		}
		b, ok := readPicture(w, r)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		id, _ := strconv.Atoi(q.Get("id"))
		name, link := "an asset", ""
		err := s.withGLPI(ctx, func(c *glpi.Client) error {
			a, err := c.FindAsset(ctx, glpi.Item{Type: q.Get("type"), ID: id})
			if err != nil {
				return err
			}
			if a.Name != "" {
				name = a.Name
			}
			now, title := time.Now(), a.Name
			if title == "" {
				title = fmt.Sprintf("%s %d", a.Type, a.ID)
			}
			if what != "" {
				title += ", " + what
			}
			file := strings.Trim(fileRE.ReplaceAllString(title, "-"), "-")
			link, err = c.AddPicture(ctx, a, title+", "+now.Format("2006-01-02 15:04"), note, clip(file, 80)+now.Format("-20060102-150405.jpg"), b)
			return err
		})
		client, _ := strconv.Atoi(q.Get("client"))
		if s.store.Get().client(client) == nil {
			client = 0
		}
		s.events.add(r.Context(), client, "Add a picture of "+name+" to GLPI", err)
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, map[string]string{"url": link})
	})
	mux.HandleFunc("POST /api/pictures/links", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		n, page := 0, s.pageOf(r)
		err := s.withGLPI(ctx, func(c *glpi.Client) (err error) {
			n, err = c.PictureLinks(ctx, page+"#picture/")
			return err
		})
		s.events.add(r.Context(), 0, `Add "Take picture" to the assets in GLPI`, err)
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, map[string]any{"changed": n, "page": page})
	})
}
