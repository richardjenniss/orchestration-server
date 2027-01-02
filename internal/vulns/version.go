package vulns

import (
	"cmp"
	"strings"
	"unicode"
)

// Every kind of system orders its versions in its own way, so each has a
// function here. All return -1, 0 or 1.

func digit(c byte) bool  { return c >= '0' && c <= '9' }
func letter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// number takes the digits at the start of s, without zeros in front.
func number(s string) (n, rest string) {
	i := 0
	for i < len(s) && digit(s[i]) {
		i++
	}
	return strings.TrimLeft(s[:i], "0"), s[i:]
}

func compareNumbers(a, b string) int {
	return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
}

func cutEpoch(s string) (epoch, rest string) {
	if e, r, ok := strings.Cut(s, ":"); ok {
		e, _ = number(e)
		return e, r
	}
	return "", s
}

// compareDpkg follows deb-version(7).
func compareDpkg(a, b string) int {
	ea, a := cutEpoch(a)
	eb, b := cutEpoch(b)
	if c := compareNumbers(ea, eb); c != 0 {
		return c
	}
	split := func(s string) (string, string) {
		if i := strings.LastIndexByte(s, '-'); i >= 0 {
			return s[:i], s[i+1:]
		}
		return s, ""
	}
	ua, ra := split(a)
	ub, rb := split(b)
	return cmp.Or(dpkgPart(ua, ub), dpkgPart(ra, rb))
}

func dpkgPart(a, b string) int {
	order := func(s string) int {
		switch {
		case s == "" || digit(s[0]):
			return 0
		case s[0] == '~':
			return -1
		case letter(s[0]):
			return int(s[0])
		}
		return int(s[0]) + 256
	}
	for a != "" || b != "" {
		for a != "" && !digit(a[0]) || b != "" && !digit(b[0]) {
			x, y := order(a), order(b)
			if x != y {
				return cmp.Compare(x, y)
			}
			a, b = a[1:], b[1:]
		}
		var x, y string
		x, a = number(a)
		y, b = number(b)
		if c := compareNumbers(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// compareRPM follows rpm's own rules for epoch:version-release.
func compareRPM(a, b string) int {
	ea, a := cutEpoch(a)
	eb, b := cutEpoch(b)
	if c := compareNumbers(ea, eb); c != 0 {
		return c
	}
	va, ra, _ := strings.Cut(a, "-")
	vb, rb, _ := strings.Cut(b, "-")
	if c := rpmPart(va, vb); c != 0 || ra == "" || rb == "" {
		return c
	}
	return rpmPart(ra, rb)
}

func rpmPart(a, b string) int {
	skip := func(s string) string {
		return strings.TrimLeftFunc(s, func(r rune) bool { return r != '~' && r != '^' && (r > 127 || !digit(byte(r)) && !letter(byte(r))) })
	}
	for {
		a, b = skip(a), skip(b)
		if ta, tb := strings.HasPrefix(a, "~"), strings.HasPrefix(b, "~"); ta || tb {
			if ta != tb {
				if ta {
					return -1
				}
				return 1
			}
			a, b = a[1:], b[1:]
			continue
		}
		if ca, cb := strings.HasPrefix(a, "^"), strings.HasPrefix(b, "^"); ca || cb {
			switch {
			case ca && cb:
				a, b = a[1:], b[1:]
				continue
			case ca && b == "" || cb && a != "":
				return 1
			}
			return -1
		}
		if a == "" || b == "" {
			return cmp.Compare(min(len(a), 1), min(len(b), 1))
		}
		if digit(a[0]) != digit(b[0]) {
			if digit(a[0]) {
				return 1
			}
			return -1
		}
		var x, y string
		if digit(a[0]) {
			x, a = number(a)
			y, b = number(b)
			if c := compareNumbers(x, y); c != 0 {
				return c
			}
			continue
		}
		word := func(s string) (string, string) {
			i := 0
			for i < len(s) && letter(s[i]) {
				i++
			}
			return s[:i], s[i:]
		}
		x, a = word(a)
		y, b = word(b)
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
}

// compareAPK follows apk-tools: 1.2.3b_rc1_p2-r4.
func compareAPK(a, b string) int {
	type parts struct {
		main, letter string
		suffix       []string
		rel          string
	}
	split := func(s string) (p parts) {
		if i := strings.LastIndex(s, "-r"); i >= 0 {
			s, p.rel = s[:i], strings.TrimLeft(s[i+2:], "0")
		}
		l := strings.Split(s, "_")
		p.main, p.suffix = l[0], l[1:]
		if n := len(p.main); n > 0 && letter(p.main[n-1]) {
			p.main, p.letter = p.main[:n-1], p.main[n-1:]
		}
		return p
	}
	x, y := split(a), split(b)
	if c := Compare(x.main, y.main); c != 0 {
		return c
	}
	if c := cmp.Compare(x.letter, y.letter); c != 0 {
		return c
	}
	rank := func(s string) int {
		w := strings.TrimRight(s, "0123456789")
		switch w {
		case "alpha":
			return -4
		case "beta":
			return -3
		case "pre":
			return -2
		case "rc":
			return -1
		case "":
			return 0
		}
		return 1
	}
	for i := range max(len(x.suffix), len(y.suffix)) {
		var s, t string
		if i < len(x.suffix) {
			s = x.suffix[i]
		}
		if i < len(y.suffix) {
			t = y.suffix[i]
		}
		if c := cmp.Compare(rank(s), rank(t)); c != 0 {
			return c
		}
		n := func(s string) string { return strings.TrimLeft(strings.TrimLeftFunc(s, unicode.IsLetter), "0") }
		if c := compareNumbers(n(s), n(t)); c != 0 {
			return c
		}
	}
	return compareNumbers(x.rel, y.rel)
}

// Compare orders the versions of everything else, such as 24.09, 1.0.2k,
// 15.2(4)E6 and 21.4R3-S5. A part that is missing counts as zero, and * is
// higher than everything.
func Compare(a, b string) int {
	a, b = strings.ToLower(a), strings.ToLower(b)
	next := func(s string) (tok, rest string) {
		for s != "" && !digit(s[0]) && !letter(s[0]) && s[0] != '*' {
			s = s[1:]
		}
		if s == "" {
			return "", ""
		}
		if s[0] == '*' {
			return "*", s[1:]
		}
		i := 1
		for i < len(s) && (digit(s[0]) && digit(s[i]) || letter(s[0]) && letter(s[i])) {
			i++
		}
		return s[:i], s[i:]
	}
	// before ranks a word against no word: test versions come first, and letters such as in 1.0.2k later.
	before := func(w string) int {
		switch w {
		case "alpha", "beta", "rc", "pre", "preview", "dev", "a", "b":
			if len(w) > 1 {
				return -1
			}
		}
		return 1
	}
	for a != "" || b != "" {
		var x, y string
		x, a = next(a)
		y, b = next(b)
		if x == y {
			continue
		}
		if x == "*" {
			return 1
		}
		if y == "*" {
			return -1
		}
		nx, ny := x == "" || digit(x[0]), y == "" || digit(y[0])
		switch {
		case nx && ny:
			if c := compareNumbers(strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")); c != 0 {
				return c
			}
		case nx: // 1.0.1 and 1.0k
			if x == "" {
				return -before(y)
			}
			return 1
		case ny:
			if y == "" {
				return before(x)
			}
			return -1
		default:
			return cmp.Compare(x, y)
		}
	}
	return 0
}
