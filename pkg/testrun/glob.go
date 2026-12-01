package testrun

import (
	"path"
	"strings"
)

// MatchPath reports whether a slash-separated, repo-relative path matches a
// path glob. Segments are matched with path.Match (`*`, `?`, `[...]` within
// one segment); a `**` segment matches zero or more whole segments.
//
// Used for selective.yml `match`, `exclude` and `sources`, and for globs an
// agent passes as test inputs.
func MatchPath(pattern, name string) bool {
	pattern = strings.Trim(pattern, "/")
	name = strings.Trim(name, "/")
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchSegments(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive ** segments.
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegments(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], segs[0])
		if err != nil || !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// IsGlob reports whether s contains path glob metacharacters.
func IsGlob(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// globBase returns the longest leading directory of a path glob that has no
// metacharacters, e.g. "front/test" for "front/test/**/*_test.exs".
func globBase(pattern string) string {
	segs := strings.Split(strings.Trim(pattern, "/"), "/")
	var base []string
	for _, s := range segs[:len(segs)-1] {
		if IsGlob(s) {
			break
		}
		base = append(base, s)
	}
	return strings.Join(base, "/")
}

// MatchName reports whether a block or job name matches an include-rule glob
// as SEM_SELECTION v1 defines it: `*` is any run of characters, `?` is one
// character, everything else is literal; the whole name must match and case
// matters.
func MatchName(pattern, name string) bool {
	p, n := []rune(pattern), []rune(name)
	// Classic wildcard matching with backtracking on the last `*`.
	pi, ni := 0, 0
	star, mark := -1, 0
	for ni < len(n) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == n[ni]):
			pi++
			ni++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ni
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			ni = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
