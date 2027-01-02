package glpi

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
)

// upload is a body of multipart/form-data, which GLPI wants for files.
type upload struct {
	kind string
	body []byte
}

// SendDocument adds a file and links it to these computers. It returns the page of
// the document.
func (c *Client) SendDocument(ctx context.Context, name, comment, file string, content []byte, computers []int) (string, error) {
	about, err := json.Marshal(F{"input": F{"name": cut(name), "comment": comment, "entities_id": c.entity, "is_recursive": 1, "_filename": []string{file}}})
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
	for _, n := range computers {
		if _, err := c.add(ctx, "Document_Item", F{"documents_id": id, "itemtype": "Computer", "items_id": n, "entities_id": c.entity, "is_recursive": 1}); err != nil {
			c.remove(ctx, "Document", id)
			return "", err
		}
	}
	return c.link("document", id), nil
}
