package nltest

import (
	"path"
	"strings"
)

// matchGlob reports whether slash-separated relPath matches pattern.
// Supports '*', '?', and '**' path segments.
func matchGlob(pattern, relPath string) bool {
	pattern = strings.TrimPrefix(strings.TrimSpace(pattern), "./")
	relPath = strings.TrimPrefix(relPath, "./")
	if pattern == "" {
		return false
	}
	if pattern == "**" {
		return true
	}
	pSegs := strings.Split(pattern, "/")
	rSegs := strings.Split(relPath, "/")
	return matchSegments(pSegs, rSegs)
}

func matchSegments(pSegs, rSegs []string) bool {
	for len(pSegs) > 0 {
		p := pSegs[0]
		if p == "**" {
			// Collapse consecutive '**' segments.
			for len(pSegs) > 1 && pSegs[1] == "**" {
				pSegs = pSegs[1:]
			}
			if len(pSegs) == 1 {
				return true
			}
			for i := 0; i <= len(rSegs); i++ {
				if matchSegments(pSegs[1:], rSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(rSegs) == 0 {
			return false
		}
		matched, err := path.Match(p, rSegs[0])
		if err != nil || !matched {
			return false
		}
		pSegs = pSegs[1:]
		rSegs = rSegs[1:]
	}
	return len(rSegs) == 0
}

func matchAnyGlob(patterns []string, relPath string) bool {
	for _, p := range patterns {
		if matchGlob(p, relPath) {
			return true
		}
	}
	return false
}
