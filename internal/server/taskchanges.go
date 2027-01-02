package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Change is one of our own settings that a task changed.
type Change struct {
	What string `json:"what"`
	From string `json:"from"`
	To   string `json:"to"`
}

// changes remembers the settings from before a request. Its first task shows
// what is different since then.
type changes struct {
	mu sync.Mutex
	st *State
}

// Parts of the state that change by themselves, or that say nothing to people.
var quietKeys = []string{"version", "inventory", "inventoryAt", "firstSeen", "lastIp", "nvram", "secureNvram", "tpmData", "tpmBack", "tpmKey", "deploy", "test", "backup", "restore", "scan", "firmwareJob", "health", "copy",
	"waiting", "back", "windows", "next", "lastStart", "uses", "madeDisks", "lastMonitor", "token", "runs", "findings", "alerts", "hostHealth", "hostFirmware", "secret", "tlsCert",
	"tlsKey", "nextId", "winKey", "copies", "due", "updated", "id", "uuid", "storageKey", "certs", "data", "seen", "lastSeen", "files", "adminHash",
	"serverTemplates", "applied", "serviceKey", "serviceCa", "created", "found", "portVlans"}

// The same for a service. Its steps tell this already.
var quietService = []string{"state", "error", "on", "template", "first", "archive", "version"}

const maxChanges = 80

// since lists what is different now, for the clients only for the given one.
func (c *changes) since(now *State, client int) []Change {
	if c == nil || now == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.st
	c.st = now
	if was == nil || was == now {
		return nil
	}
	a, b := generic(was), generic(now)
	if client == 0 {
		delete(a, "clients")
		delete(b, "clients")
	} else {
		a = map[string]any{"client": generic(was.client(client))}
		b = map[string]any{"client": generic(now.client(client))}
		if len(a["client"].(map[string]any)) == 0 || len(b["client"].(map[string]any)) == 0 {
			return nil // it is new or was deleted
		}
	}
	var out []Change
	compare(&out, nil, "", a, b)
	return out
}

func generic(v any) map[string]any {
	out := map[string]any{}
	if b, err := json.Marshal(v); err == nil {
		json.Unmarshal(b, &out)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func compare(out *[]Change, path []string, key string, a, b any) {
	if len(*out) >= maxChanges || reflect.DeepEqual(a, b) {
		return
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if (aok || a == nil) && (bok || b == nil) && (aok || bok) {
		for _, k := range slices.Sorted(keysOf(am, bm)) {
			if !slices.Contains(quietKeys, k) && !(len(path) > 0 && path[0] == "services" && slices.Contains(quietService, k)) {
				compare(out, append(slices.Clone(path), wordsOf(k)), k, am[k], bm[k])
			}
		}
		return
	}
	al, aok := a.([]any)
	bl, bok := b.([]any)
	if (aok || a == nil) && (bok || b == nil) && (aok || bok) && (objects(al) || objects(bl)) {
		x, y := byKey(al), byKey(bl)
		for _, k := range slices.Sorted(keysOf(x, y)) {
			name := k
			for _, m := range []any{y[k], x[k]} {
				if m, _ := m.(map[string]any); m != nil {
					if n, _ := m["name"].(string); n != "" {
						name = n
					} else if n, _ := m["kind"].(string); len(path) > 0 && path[0] == "services" && serviceKinds[n].Name != "" {
						name = serviceKinds[n].Name
					}
				}
			}
			switch {
			case x[k] == nil:
				*out = append(*out, Change{What: strings.Join(path, " › ") + " › " + name, To: "added"})
				compare(out, append(slices.Clone(path), name), "", nil, y[k])
			case y[k] == nil:
				*out = append(*out, Change{What: strings.Join(path, " › ") + " › " + name, To: "removed"})
			default:
				compare(out, append(slices.Clone(path), name), "", x[k], y[k])
			}
		}
		return
	}
	from, to := shown(key, a), shown(key, b)
	if a == nil && to == "" || b == nil && from == "" {
		return
	}
	*out = append(*out, Change{What: strings.Join(path, " › "), From: from, To: to})
}

func keysOf(a, b map[string]any) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range a {
			if !yield(k) {
				return
			}
		}
		for k := range b {
			if _, both := a[k]; !both && !yield(k) {
				return
			}
		}
	}
}

func objects(l []any) bool {
	return len(l) > 0 && !slices.ContainsFunc(l, func(x any) bool { _, ok := x.(map[string]any); return !ok })
}

// byKey finds the same entry in both lists.
func byKey(l []any) map[string]any {
	out := map[string]any{}
	for i, x := range l {
		m, _ := x.(map[string]any)
		k := fmt.Sprint(i + 1)
		for _, n := range []string{"id", "mac", "domain", "name"} {
			if s, ok := m[n].(string); ok && s != "" {
				k = s
				break
			}
			if f, ok := m[n].(float64); ok {
				k = fmt.Sprint(f)
				break
			}
		}
		out[k] = x
	}
	return out
}

var secretKeyRE = regexp.MustCompile(`(?i)(password|passwordHash|passphrase|secret|secrets|token|hash|^key|key|community|simPin)$`)

// Keys that only sound like a secret.
var openKeys = []string{"storageKey", "keyMode", "publicKey"}

func isSecretKey(k string) bool { return secretKeyRE.MatchString(k) && !slices.Contains(openKeys, k) }

func shown(key string, v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		if x != "" && isSecretKey(key) {
			return trace.Hidden
		}
		return trace.Mask(clip(x, 300), nil)
	case bool:
		return map[bool]string{true: "on", false: "off"}[x]
	case []any:
		l := make([]string, len(x))
		for i := range x {
			l[i] = shown(key, x[i])
		}
		return clip(strings.Join(l, ", "), 300)
	case map[string]any:
		return "..."
	}
	return fmt.Sprint(v)
}

var shortWords = map[string]string{"vm": "VM", "vms": "VMs", "dns": "DNS", "dhcp": "DHCP", "mb": "MB", "mac": "MAC", "iso": "ISO", "usb": "USB", "nics": "network adapters", "ct": "container", "glpi": "GLPI", "san": "iSCSI", "ip": "IP", "gui": "GUI", "url": "URL"}

// wordsOf makes "memoryMb" readable: memory MB.
func wordsOf(k string) string {
	var l []string
	from := 0
	for i, r := range k {
		if i > from && unicode.IsUpper(r) && !unicode.IsUpper(rune(k[i-1])) {
			l, from = append(l, k[from:i]), i
		}
	}
	l = append(l, k[from:])
	for i, w := range l {
		w = strings.ToLower(w)
		if s := shortWords[w]; s != "" {
			w = s
		}
		l[i] = w
	}
	return strings.Join(l, " ")
}

// secretCache keeps the secrets of the settings, which every recorded command
// is checked for.
type secretCache struct {
	mu  sync.Mutex
	of  *State
	out []string
}

func (c *secretCache) get(st *State) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.of == st {
		return c.out
	}
	c.of, c.out = st, nil
	seen := map[string]bool{}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch x := v.(type) {
		case string:
			if len(x) >= 4 && !seen[x] && isSecretKey(key) && key != "simPin" /* too short, it would hide other numbers */ {
				seen[x] = true
				c.out = append(c.out, x)
			}
		case []any:
			for _, y := range x {
				walk(key, y)
			}
		case map[string]any:
			for k, y := range x {
				walk(k, y)
			}
		}
	}
	for k, v := range generic(st) {
		walk(k, v)
	}
	return c.out
}
