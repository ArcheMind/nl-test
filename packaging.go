package nltest

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultConcurrency is the default global active-agent cap across all tests/packages.
	DefaultConcurrency = 3
	// DefaultContextWindow is the default per-agent context window in tokens.
	DefaultContextWindow = 25000
)

// FileSlice represents a whole file or a bounded line-range segment of a file.
// StartLine and EndLine are 1-indexed inclusive when non-zero.
type FileSlice struct {
	Path                   string `json:"path"`
	StartLine              int    `json:"start_line,omitempty"`
	EndLine                int    `json:"end_line,omitempty"`
	EstimatedContentTokens int    `json:"estimated_content_tokens"`
}

// IsWholeFile reports whether this slice covers the entire file.
func (s FileSlice) IsWholeFile() bool {
	return s.StartLine == 0 && s.EndLine == 0
}

// Display returns a human-readable label for prompts and logs.
func (s FileSlice) Display() string {
	if s.IsWholeFile() {
		return s.Path
	}
	return fmt.Sprintf("%s (lines %d-%d)", s.Path, s.StartLine, s.EndLine)
}

// FilePackage is the minimum schedulable verification unit (test x file package).
// Sum of EstimatedContentTokens across Slices is bounded to <= 2/3 of ContextWindow.
type FilePackage struct {
	Index                  int         `json:"index"`
	Slices                 []FileSlice `json:"slices"`
	EstimatedContentTokens int         `json:"estimated_content_tokens"`
}

// Files returns the unique workspace-relative file paths referenced by this package.
func (p FilePackage) Files() []string {
	if len(p.Slices) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(p.Slices))
	out := make([]string, 0, len(p.Slices))
	for _, s := range p.Slices {
		if _, ok := seen[s.Path]; ok {
			continue
		}
		seen[s.Path] = struct{}{}
		out = append(out, s.Path)
	}
	return out
}

// Labels returns display labels for all slices in this package.
func (p FilePackage) Labels() []string {
	if len(p.Slices) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.Slices))
	for _, s := range p.Slices {
		out = append(out, s.Display())
	}
	return out
}

// EstimateContentTokens returns a conservative character-class upper bound
// used strictly for file-package packing so content cannot exceed the 2/3
// context-window package budget: CJK/fullwidth runes count 1 token each, ASCII
// counts ceil(n/4), other runes and invalid UTF-8 bytes count their byte length.
// It is an upper-bound packing metric, distinct from provider-measured runtime context usage.
func EstimateContentTokens(content []byte) int {
	ascii, tokens := 0, 0
	for i := 0; i < len(content); {
		r, size := utf8.DecodeRune(content[i:])
		i += size
		switch {
		case r < utf8.RuneSelf:
			ascii++
		case r == utf8.RuneError && size == 1:
			tokens++
		case isCJKOrFullwidth(r):
			tokens++
		default:
			tokens += size
		}
	}
	return tokens + (ascii+3)/4
}

func isCJKOrFullwidth(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		(r >= 0x3000 && r <= 0x303F) || // CJK symbols and punctuation
		(r >= 0xFF00 && r <= 0xFFEF) // halfwidth and fullwidth forms
}

// PackageBudget returns the maximum estimated file-content tokens allowed per
// package: 2/3 of contextWindow (minimum 1).
func PackageBudget(contextWindow int) int {
	if contextWindow <= 0 {
		contextWindow = DefaultContextWindow
	}
	budget := (contextWindow * 2) / 3
	if budget < 1 {
		budget = 1
	}
	return budget
}

// BuildFilePackages partitions files into deterministic FilePackages whose sum
// of EstimatedContentTokens does not exceed PackageBudget(contextWindow).
// Oversize files are split into bounded line segments; if a single line
// exceeds the package budget, an explicit error is returned rather than
// violating the cap.
func BuildFilePackages(workDir string, files []string, contextWindow int) ([]FilePackage, error) {
	if len(files) == 0 {
		return nil, nil
	}
	budget := PackageBudget(contextWindow)

	seen := make(map[string]struct{}, len(files))
	ordered := make([]string, 0, len(files))
	for _, f := range files {
		if f == "" {
			continue
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		ordered = append(ordered, f)
	}
	sort.Strings(ordered)
	if len(ordered) == 0 {
		return nil, nil
	}

	var allSlices []FileSlice
	for _, relPath := range ordered {
		slices, err := sliceFileForBudget(workDir, relPath, budget)
		if err != nil {
			return nil, err
		}
		allSlices = append(allSlices, slices...)
	}

	var packages []FilePackage
	cur := FilePackage{Index: 0}
	for _, sl := range allSlices {
		if len(cur.Slices) > 0 && cur.EstimatedContentTokens+sl.EstimatedContentTokens > budget {
			packages = append(packages, cur)
			cur = FilePackage{Index: len(packages)}
		}
		cur.Slices = append(cur.Slices, sl)
		cur.EstimatedContentTokens += sl.EstimatedContentTokens
	}
	if len(cur.Slices) > 0 {
		packages = append(packages, cur)
	}
	return packages, nil
}

func sliceFileForBudget(workDir, relPath string, budget int) ([]FileSlice, error) {
	absPath := filepath.Join(workDir, filepath.FromSlash(relPath))
	data, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			gitCmd := exec.Command("git", "-C", workDir, "show", "HEAD:"+relPath)
			if blob, gitErr := gitCmd.Output(); gitErr == nil {
				data = blob
			} else {
				return nil, fmt.Errorf("read file %s: %w (and git HEAD:%s unavailable: %v)", relPath, err, relPath, gitErr)
			}
		} else {
			return nil, fmt.Errorf("read file %s: %w", relPath, err)
		}
	}

	est := EstimateContentTokens(data)
	if est <= budget {
		return []FileSlice{{
			Path:                   relPath,
			EstimatedContentTokens: est,
		}}, nil
	}

	// Split oversize file into bounded line segments.
	lines := bytes.SplitAfter(data, []byte("\n"))
	// Trim trailing empty split artifact after final newline.
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return []FileSlice{{
			Path:                   relPath,
			EstimatedContentTokens: 0,
		}}, nil
	}

	// Per-line ASCII rounding makes the summed estimate >= the whole-content estimate.
	var slices []FileSlice
	startLine := 1
	curTokens := 0
	for i, line := range lines {
		lineNum := i + 1
		lineTokens := EstimateContentTokens(line)
		if lineTokens > budget {
			return nil, fmt.Errorf("oversize line in %s (line %d: estimated %d content tokens > 2/3 window budget %d)", relPath, lineNum, lineTokens, budget)
		}
		if lineNum > startLine && curTokens+lineTokens > budget {
			slices = append(slices, FileSlice{
				Path:                   relPath,
				StartLine:              startLine,
				EndLine:                lineNum - 1,
				EstimatedContentTokens: curTokens,
			})
			startLine = lineNum
			curTokens = 0
		}
		curTokens += lineTokens
	}
	slices = append(slices, FileSlice{
		Path:                   relPath,
		StartLine:              startLine,
		EndLine:                len(lines),
		EstimatedContentTokens: curTokens,
	})
	return slices, nil
}
