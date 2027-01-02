package winserver

import (
	"encoding/json"
	"slices"
	"sync"
)

// Feature is a role, a part of one, or a feature, as Windows Server 2025 lists them.
type Feature struct {
	Name   string   `json:"name"`
	Title  string   `json:"title"`
	Text   string   `json:"text,omitempty"`
	Parent string   `json:"parent,omitempty"`
	Needs  []string `json:"needs,omitempty"`
	Kind   string   `json:"kind"`          // role, service or feature
	GUI    bool     `json:"gui,omitempty"` // not in Server Core
}

// Features is the list from data/features.json. See docs/DESIGN.md for how it was made.
var Features = sync.OnceValue(func() []Feature {
	var l []Feature
	if err := json.Unmarshal([]byte(data("features.json")), &l); err != nil {
		panic(err)
	}
	return l
})

var byName = sync.OnceValue(func() map[string]bool {
	m := map[string]bool{}
	for _, f := range Features() {
		m[f.Name] = true
	}
	return m
})

// Known says whether there is a feature with this name.
func Known(name string) bool { return byName()[name] }

// Lowest leaves out the features that another one in the list is a part of,
// because Windows installs those by itself. Asked for one of them by its name,
// it installs parts that are not in the list too.
func Lowest(names []string) []string {
	parent := map[string]string{}
	for _, f := range Features() {
		parent[f.Name] = f.Parent
	}
	above := map[string]bool{}
	for _, n := range names {
		for p := parent[n]; p != ""; p = parent[p] {
			above[p] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return above[n] })
}
