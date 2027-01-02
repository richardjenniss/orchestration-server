package glpi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"slices"
	"strconv"
	"strings"
)

// upload is a body of multipart/form-data, which GLPI wants for files.
type upload struct {
	kind string
	body []byte
}

// Item is an entry of GLPI that something belongs to.
type Item struct {
	Type string `json:"type"` // such as Computer
	ID   int    `json:"id"`
}

// SendDocument adds a file and links it to these computers. It returns the page of
// the document.
func (c *Client) SendDocument(ctx context.Context, name, comment, file string, content []byte, computers []int) (string, error) {
	var l []Item
	for _, n := range computers {
		l = append(l, Item{"Computer", n})
	}
	return c.attach(ctx, c.entity, name, comment, file, content, l)
}

func (c *Client) attach(ctx context.Context, entity int, name, comment, file string, content []byte, to []Item) (string, error) {
	about, err := json.Marshal(F{"input": F{"name": cut(name), "comment": comment, "entities_id": entity, "is_recursive": 1, "_filename": []string{file}}})
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	w.WriteField("uploadManifest", string(about))
	f, err := w.CreateFormFile("filename[0]", file)
	if err != nil {
		return "", err
	}
	f.Write(content)
	w.Close()
	var r Row
	if err := c.call(ctx, "POST", "Document", &upload{w.FormDataContentType(), b.Bytes()}, &r, nil); err != nil {
		return "", err
	}
	id := r.Int("id")
	if id == 0 {
		return "", &Error{Code: "without an id for the new document"}
	}
	for _, x := range to {
		if _, err := c.add(ctx, "Document_Item", F{"documents_id": id, "itemtype": x.Type, "items_id": x.ID, "entities_id": entity, "is_recursive": 1}); err != nil {
			c.remove(ctx, "Document", id)
			return "", err
		}
	}
	return c.link("document", id), nil
}

// ---- pictures ----

// PictureTypes are the kinds of assets that can have pictures.
var PictureTypes = []string{"Computer", "NetworkEquipment", "Monitor", "Printer", "Peripheral", "Phone", "Rack"}

// Asset is one of them.
type Asset struct {
	Item
	Name   string `json:"name"`
	URL    string `json:"url"`
	entity int
}

// FindAsset reads an asset by its number.
func (c *Client) FindAsset(ctx context.Context, x Item) (a *Asset, err error) {
	if !slices.Contains(PictureTypes, x.Type) || x.ID < 1 {
		return nil, errors.New("there are no pictures for this kind of entry")
	}
	err = c.everywhere(ctx, func() error { a, err = c.asset(ctx, x); return err })
	return a, err
}

func (c *Client) asset(ctx context.Context, x Item) (*Asset, error) {
	var r Row
	err := c.call(ctx, "GET", fmt.Sprintf("%s/%d", x.Type, x.ID), nil, &r, nil)
	var e *Error
	if errors.As(err, &e) && e.Code == "ERROR_ITEM_NOT_FOUND" || err == nil && r.Int("is_deleted") != 0 {
		return nil, errors.New("GLPI doesn't have this asset any more")
	}
	if err != nil {
		return nil, err
	}
	return &Asset{Item: x, Name: r.Str("name"), URL: c.link(strings.ToLower(x.Type), x.ID), entity: r.Int("entities_id")}, nil
}

// AddPicture attaches a JPEG to an asset, in the entity of that asset.
func (c *Client) AddPicture(ctx context.Context, a *Asset, name, comment, file string, jpeg []byte) (link string, err error) {
	err = c.everywhere(ctx, func() error {
		link, err = c.attach(ctx, a.entity, name, comment, file, jpeg, []Item{a.Item})
		return err
	})
	return link, err
}

// Picture is one that GLPI has.
type Picture struct {
	ID      int
	Name    string
	Comment string
	Date    string // as GLPI writes it, in its own time zone
	URL     string
	File    []byte
}

// Pictures returns the newest pictures of an asset, and how many more documents it has.
// What is no picture, or larger than GLPI lets us have, is left out.
func (c *Client) Pictures(ctx context.Context, a *Asset, most int) (l []Picture, more int, err error) {
	err = c.everywhere(ctx, func() error {
		docs, err := c.children(ctx, a.Type, a.ID, "Document_Item")
		if err != nil {
			return err
		}
		slices.SortFunc(docs, func(x, y Row) int { return cmp.Compare(y.Int("documents_id"), x.Int("documents_id")) })
		for i, d := range docs {
			id := d.Int("documents_id")
			if len(l) == most {
				more = len(docs) - i
				break
			}
			var r Row
			path := "Document/" + strconv.Itoa(id)
			if err := c.call(ctx, "GET", path, nil, &r, nil); fatal(err) {
				return err
			} else if err != nil || r.Int("is_deleted") != 0 || r.Str("mime") != "image/jpeg" && r.Str("mime") != "image/png" {
				continue
			}
			status, _, b, err := c.raw(ctx, "GET", path, nil, map[string]string{"Accept": "application/octet-stream"})
			if err != nil {
				return fmt.Errorf("%w: %w", errConnection, err)
			}
			if status != 200 {
				continue // the file is gone
			}
			l = append(l, Picture{ID: id, Name: r.Str("name"), Comment: r.Str("comment"), Date: r.Str("date_creation"), URL: c.link("document", id), File: b})
		}
		return nil
	})
	return l, more, err
}

// PictureLinks adds "Take picture" to the links that GLPI shows with each asset. They
// lead to base, followed by the kind and the number of the asset. Those that are
// there already get the new address. It returns how many changed.
func (c *Client) PictureLinks(ctx context.Context, base string) (n int, err error) {
	var in struct {
		Conf Row `json:"cfg_glpi"`
	}
	if err := c.call(ctx, "GET", "getGlpiConfig", nil, &in, nil); err != nil {
		return 0, err
	}
	number := "{{ ID }}"
	if v, _, _ := strings.Cut(in.Conf.Str("version"), "."); v == "9" || v == "10" {
		number = "[ID]"
	}
	err = c.everywhere(ctx, func() error {
		old, err := c.list(ctx, "Link", nil)
		if err != nil {
			return err
		}
		for _, kind := range PictureTypes {
			if kind == "Rack" {
				continue // GLPI shows no links there
			}
			want, tail := base+kind+"/"+number, "/#picture/"+kind+"/"
			i := slices.IndexFunc(old, func(r Row) bool { return strings.Contains(r.Str("link"), tail) })
			if i >= 0 {
				if old[i].Str("link") == want {
					continue
				}
				if err := c.update(ctx, "Link", old[i].Int("id"), F{"link": want}); err != nil {
					return err
				}
				n++
				continue
			}
			// Without data, which is only for files, GLPI counts the link but doesn't show it.
			id, err := c.add(ctx, "Link", F{"name": "Take picture", "link": want, "data": "", "open_window": 1, "entities_id": 0, "is_recursive": 1})
			if err != nil {
				return err
			}
			if _, err := c.add(ctx, "Link_Itemtype", F{"links_id": id, "itemtype": kind}); err != nil {
				c.remove(ctx, "Link", id)
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}
