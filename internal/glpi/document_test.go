package glpi

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
)

func TestSendDocument(t *testing.T) {
	g := &glpitest.GLPI{}
	ts := httptest.NewServer(g)
	defer ts.Close()
	ctx := context.Background()
	c, err := Open(ctx, Login{Address: ts.URL, User: "orch", Password: "secret", AllowHTTP: true, Entity: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	link, err := c.SendDocument(ctx, "RFC 2544, 100 and 101", "new cable", "test.pdf", []byte("%PDF-1.7"), []int{7, 8})
	if err != nil || !strings.Contains(link, "document") {
		t.Fatal(link, err)
	}
	d, l := g.Rows("Document"), g.Rows("Document_Item")
	if len(d) != 1 || d[0]["name"] != "RFC 2544, 100 and 101" || string(g.File) != "%PDF-1.7" {
		t.Errorf("%v %q", d, g.File)
	}
	if len(l) != 2 || l[1]["itemtype"] != "Computer" || l[1]["items_id"] != 8.0 {
		t.Errorf("%v", l)
	}
	g.Refuse = "Document_Item" // a document that belongs to nothing is of no use
	if _, err := c.SendDocument(ctx, "x", "", "x.pdf", nil, []int{7}); err == nil || len(g.Rows("Document")) != 1 {
		t.Error("the document stayed without its computer", err)
	}
}
