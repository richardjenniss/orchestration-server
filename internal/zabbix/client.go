// Package zabbix speaks to the API of a Zabbix server, version 7.0.
package zabbix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Client signs in when it has to. Several goroutines can use it.
type Client struct {
	URL      string // without api_jsonrpc.php
	User     string
	Password string
	HTTP     *http.Client

	mu    sync.Mutex
	token string
}

// Error is a refusal by Zabbix.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data"`
}

func (e *Error) Error() string {
	t := strings.TrimSuffix(strings.TrimSpace(e.Data), ".")
	if t == "" {
		t = strings.TrimSuffix(e.Message, ".")
	}
	return "Zabbix refuses it: " + t
}

// signedOut tells whether a new sign-in can help.
func (e *Error) signedOut() bool {
	return strings.Contains(e.Data, "re-login") || strings.Contains(e.Data, "Not authorized") || strings.Contains(e.Data, "Not authorised")
}

// P are the parameters of a call.
type P = map[string]any

const maxAnswer = 256 << 20

func (c *Client) post(ctx context.Context, token, method string, params, out any) error {
	b, err := json.Marshal(P{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", c.URL+"/api_jsonrpc.php", bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json-rpc")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	a, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	defer a.Body.Close()
	b, err = io.ReadAll(io.LimitReader(a.Body, maxAnswer))
	if err != nil {
		return err
	}
	var in struct {
		Result json.RawMessage `json:"result"`
		Error  *Error          `json:"error"`
	}
	if a.StatusCode != http.StatusOK || json.Unmarshal(b, &in) != nil {
		return fmt.Errorf("Zabbix answers with %s", a.Status)
	}
	if in.Error != nil {
		return in.Error
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(in.Result, out)
}

// Call runs a method of the API, such as host.get.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	token := c.token
	c.mu.Unlock()
	for fresh := false; ; fresh = true {
		if token == "" {
			if err := c.post(ctx, "", "user.login", P{"username": c.User, "password": c.Password}, &token); err != nil {
				return err
			}
			c.mu.Lock()
			c.token = token
			c.mu.Unlock()
			fresh = true
		}
		err := c.post(ctx, token, method, params, out)
		var e *Error
		if err == nil || fresh || !errors.As(err, &e) || !e.signedOut() {
			return err
		}
		token = ""
	}
}

// Close ends the session.
func (c *Client) Close(ctx context.Context) {
	c.mu.Lock()
	token := c.token
	c.token = ""
	c.mu.Unlock()
	if token != "" {
		c.post(ctx, token, "user.logout", []string{}, nil)
	}
}

// Row is an object as Zabbix returns it: most numbers are strings.
type Row map[string]any

func (r Row) Str(k string) string {
	switch v := r[k].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (r Row) Int(k string) int64 { n, _ := strconv.ParseInt(r.Str(k), 10, 64); return n }

func (r Row) Float(k string) float64 { n, _ := strconv.ParseFloat(r.Str(k), 64); return n }

// Rows is a list of objects inside of another one, such as the tags of a host.
func (r Row) Rows(k string) (out []Row) {
	l, _ := r[k].([]any)
	for _, x := range l {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (c *Client) List(ctx context.Context, method string, params P) ([]Row, error) {
	var l []Row
	err := c.Call(ctx, method, params, &l)
	return l, err
}

// Create makes one object and returns its ID. ids is how Zabbix calls the list
// of them in its answer, such as hostids.
func (c *Client) Create(ctx context.Context, method, ids string, params P) (string, error) {
	var out map[string]any
	if err := c.Call(ctx, method, params, &out); err != nil {
		return "", err
	}
	l, _ := out[ids].([]any)
	if len(l) != 1 {
		return "", errors.New("Zabbix made nothing")
	}
	return fmt.Sprint(l[0]), nil
}

// Value is one measurement.
type Value struct {
	Host  string
	Key   string
	Value float64
	Clock int64 // Unix seconds
	NS    int
}

// Push hands measurements to items of the type trapper. The answer has an
// entry for each value: empty when it was taken.
func (c *Client) Push(ctx context.Context, l []Value) ([]string, error) {
	in := make([]P, len(l))
	for i, v := range l {
		in[i] = P{"host": v.Host, "key": v.Key, "value": strconv.FormatFloat(v.Value, 'f', -1, 64), "clock": v.Clock, "ns": v.NS}
	}
	var out struct {
		Response string `json:"response"`
		Data     []struct {
			Error string `json:"error"`
		} `json:"data"`
	}
	if err := c.Call(ctx, "history.push", in, &out); err != nil {
		return nil, err
	}
	if len(out.Data) != len(l) {
		return nil, errors.New("Zabbix did not take the values")
	}
	errs := make([]string, len(l))
	for i, d := range out.Data {
		errs[i] = d.Error
	}
	return errs, nil
}

// Quote makes a parameter for an item key.
func Quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }
