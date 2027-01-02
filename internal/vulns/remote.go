package vulns

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Remote reads parts of a file from the internet, so that a large zip file
// doesn't have to be loaded or saved as a whole.
type Remote struct {
	ctx    context.Context
	client *http.Client
	url    string
	tag    string
	Size   int64
	Tag    string // says which version of the file it is
	parts  []part // the last one used comes first
}

type part struct {
	at int64
	b  []byte
}

const (
	partSize  = 4 << 20
	partsKept = 4
)

// OpenRemote looks at the file. Its server has to support reading parts.
func OpenRemote(ctx context.Context, client *http.Client, url string) (*Remote, error) {
	q, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return nil, err
	}
	p, err := client.Do(q)
	if err != nil {
		return nil, err
	}
	p.Body.Close()
	if p.StatusCode != http.StatusOK || p.ContentLength <= 0 {
		return nil, fmt.Errorf("%s answered %s", q.URL.Host, p.Status)
	}
	return &Remote{ctx: ctx, client: client, url: url, tag: p.Header.Get("ETag"), Size: p.ContentLength, Tag: cmp.Or(p.Header.Get("ETag"), p.Header.Get("Last-Modified"))}, nil
}

func (r *Remote) ReadAt(b []byte, at int64) (n int, err error) {
	for n < len(b) {
		if at >= r.Size {
			return n, io.EOF
		}
		p, err := r.part(at / partSize * partSize)
		if err != nil {
			return n, err
		}
		c := copy(b[n:], p[at%partSize:])
		n += c
		at += int64(c)
	}
	return n, nil
}

func (r *Remote) part(at int64) ([]byte, error) {
	for i, p := range r.parts {
		if p.at == at {
			copy(r.parts[1:i+1], r.parts[:i])
			r.parts[0] = p
			return p.b, nil
		}
	}
	var b []byte
	var err error
	for try := range 4 {
		if try > 0 {
			select {
			case <-time.After(time.Duration(try*try) * time.Second):
			case <-r.ctx.Done():
				return nil, r.ctx.Err()
			}
		}
		if b, err = r.load(at, min(partSize, r.Size-at)); err == nil || errors.Is(err, errRemoteChanged) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	r.parts = append([]part{{at, b}}, r.parts[:min(len(r.parts), partsKept-1)]...)
	return b, nil
}

var errRemoteChanged = errors.New("the list was replaced by a newer one while it was loaded. Try again")

func (r *Remote) load(at, n int64) ([]byte, error) {
	q, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return nil, err
	}
	q.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", at, at+n-1))
	p, err := r.client.Do(q)
	if err != nil {
		return nil, err
	}
	defer p.Body.Close()
	if p.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("%s answered %s", q.URL.Host, p.Status)
	}
	if t := p.Header.Get("ETag"); r.tag != "" && !strings.HasPrefix(r.tag, "W/") && t != r.tag {
		return nil, errRemoteChanged
	}
	b := make([]byte, n)
	_, err = io.ReadFull(p.Body, b)
	return b, err
}
