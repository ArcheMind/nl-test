package nltest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Board keys owned by nl-test; every other front matter key is preserved.
const (
	boardVerdict     = "verdict"
	boardSummary     = "summary"
	boardLastVerdict = "last_verdict"
	boardPreflight   = "preflight"
	boardTODO        = "TODO"

	boardSectionBegin = "<!-- nl-test:begin (program-owned, rewritten every run) -->"
	boardSectionEnd   = "<!-- nl-test:end -->"
)

// board is a parsed board file: YAML front matter plus a Markdown body.
type board struct {
	front *yaml.Node
	body  string
}

// boardPath keys boards by a hash of the test id so any id maps to a distinct,
// safe file name.
func boardPath(repoRoot, ruleID string) string {
	sum := sha256.Sum256([]byte(ruleID))
	return filepath.Join(repoRoot, ".nl-test", "board", hex.EncodeToString(sum[:])+".md")
}

func parseBoard(data []byte) (*board, error) {
	s := string(data)
	first, rest, ok := cutLine(s)
	if !ok || first != "---" {
		return nil, errors.New("board does not start with a YAML front matter line \"---\"")
	}
	var front, body string
	closed := false
	for off := 0; off < len(rest); {
		line, tail, _ := cutLine(rest[off:])
		if line == "---" {
			front, body, closed = rest[:off], tail, true
			break
		}
		off = len(rest) - len(tail)
	}
	if !closed {
		return nil, errors.New("board front matter has no closing \"---\" line")
	}
	// Decoding into a map rejects duplicate keys, which a Node decode accepts.
	var probe map[string]any
	if err := yaml.Unmarshal([]byte(front), &probe); err != nil {
		return nil, fmt.Errorf("board front matter is invalid YAML: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(front), &doc); err != nil {
		return nil, fmt.Errorf("board front matter is invalid YAML: %w", err)
	}
	mapping := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		if doc.Content[0].Kind != yaml.MappingNode {
			return nil, errors.New("board front matter is not a YAML mapping")
		}
		mapping = doc.Content[0]
	}
	return &board{front: mapping, body: body}, nil
}

// cutLine splits off the first line, accepting LF or CRLF endings.
func cutLine(s string) (line, rest string, ok bool) {
	i := strings.IndexByte(s, '\n')
	if i < 0 {
		return s, "", s != ""
	}
	return strings.TrimSuffix(s[:i], "\r"), s[i+1:], true
}

func (b *board) get(key string) *yaml.Node {
	for i := 0; i+1 < len(b.front.Content); i += 2 {
		if b.front.Content[i].Value == key {
			return b.front.Content[i+1]
		}
	}
	return nil
}

func (b *board) put(key string, value *yaml.Node) {
	for i := 0; i+1 < len(b.front.Content); i += 2 {
		if b.front.Content[i].Value == key {
			b.front.Content[i+1] = value
			return
		}
	}
	b.front.Content = append(b.front.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func (b *board) setString(key, value string) {
	b.put(key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}

func (b *board) render() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("---\n")
	if len(b.front.Content) > 0 {
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(b.front); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
	}
	buf.WriteString("---\n")
	buf.WriteString(b.body)
	return buf.Bytes(), nil
}

// verdict returns the agent's PASS/FAIL verdict and summary.
func (b *board) verdict() (Status, string, error) {
	v := b.get(boardVerdict)
	if v == nil {
		return "", "", errors.New("board front matter has no verdict")
	}
	if v.Kind != yaml.ScalarNode {
		return "", "", errors.New("board verdict is not a scalar")
	}
	var summary string
	if s := b.get(boardSummary); s != nil {
		if s.Kind != yaml.ScalarNode {
			return "", "", errors.New("board summary is not a string")
		}
		summary = s.Value
	}
	switch v.Value {
	case string(StatusPass):
		return StatusPass, summary, nil
	case string(StatusFail):
		return StatusFail, summary, nil
	case boardTODO:
		return "", "", errors.New("agent left the board verdict as TODO")
	default:
		return "", "", fmt.Errorf("board verdict %q is not PASS or FAIL", v.Value)
	}
}

func boardSection(rule Rule) string {
	var b strings.Builder
	b.WriteString(boardSectionBegin + "\n")
	title := rule.Title
	if title == "" {
		title = rule.ID
	}
	fmt.Fprintf(&b, "# %s\n\n", title)
	fmt.Fprintf(&b, "- Test: `%s`\n", rule.ID)
	if len(rule.GoalChain) > 0 {
		fmt.Fprintf(&b, "- Goal chain: %s → %s\n", strings.Join(rule.GoalChain, " → "), rule.ID)
	}
	if rule.Meta {
		b.WriteString("- Project NL Test contract over the governed test definitions\n")
	}
	b.WriteString(boardSectionEnd)
	return b.String()
}

// refreshSection leaves exactly one program section, in place of the first
// complete one (or at the top), and drops stale or unpaired markers while
// keeping every other byte of the body.
func refreshSection(body, section string) string {
	type span struct{ start, end int }
	var drop []span
	insertAt := -1
	openBegin := -1
	for i := 0; i < len(body); {
		switch {
		case strings.HasPrefix(body[i:], boardSectionBegin):
			if openBegin >= 0 {
				drop = append(drop, span{openBegin, openBegin + len(boardSectionBegin)})
			}
			openBegin = i
			i += len(boardSectionBegin)
		case strings.HasPrefix(body[i:], boardSectionEnd):
			end := i + len(boardSectionEnd)
			if openBegin >= 0 {
				if insertAt < 0 {
					insertAt = openBegin
				}
				drop = append(drop, span{openBegin, end})
				openBegin = -1
			} else {
				drop = append(drop, span{i, end})
			}
			i = end
		default:
			i++
		}
	}
	if openBegin >= 0 {
		drop = append(drop, span{openBegin, openBegin + len(boardSectionBegin)})
	}
	sort.Slice(drop, func(a, b int) bool { return drop[a].start < drop[b].start })

	var out strings.Builder
	prev := 0
	for _, d := range drop {
		out.WriteString(body[prev:d.start])
		prev = d.end
		if d.start == insertAt {
			out.WriteString(section)
		} else if strings.HasPrefix(body[prev:], "\n") {
			prev++
		}
	}
	out.WriteString(body[prev:])
	if insertAt < 0 {
		return section + "\n" + out.String()
	}
	return out.String()
}

func readBoard(path string) (*board, error) {
	data, err := os.ReadFile(path)
	logf("board_read path=%q content=%q err=%v", path, data, err)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("board %s is missing", path)
		}
		return nil, fmt.Errorf("read board %s: %w", path, err)
	}
	b, err := parseBoard(data)
	if err != nil {
		return nil, fmt.Errorf("board %s: %w", path, err)
	}
	return b, nil
}

func writeBoard(path string, b *board) error {
	data, err := b.render()
	if err != nil {
		return fmt.Errorf("render board %s: %w", path, err)
	}
	return writeFileAtomic(path, data)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// readBoardVerdict is the only source of an agent verdict.
func readBoardVerdict(path string) (Status, string, error) {
	b, err := readBoard(path)
	if err != nil {
		return "", "", err
	}
	v, summary, err := b.verdict()
	if err != nil {
		return "", "", fmt.Errorf("board %s: %w", path, err)
	}
	return v, summary, nil
}

// copyBoardWithVerdict writes src to dst with its verdict replaced.
func copyBoardWithVerdict(src, dst string, v Status) error {
	b, err := readBoard(src)
	if err != nil {
		return err
	}
	b.setString(boardVerdict, string(v))
	return writeBoard(dst, b)
}

// boardRun tracks one test's board across a run so ERROR can restore it.
type boardRun struct {
	path  string
	prior []byte // nil when the board did not exist before the run
}

func newBoard(body string) *board {
	b := &board{front: &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, body: body}
	b.setString(boardVerdict, boardTODO)
	b.setString(boardSummary, "")
	b.setString(boardLastVerdict, "")
	b.put(boardPreflight, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Style: yaml.FlowStyle})
	return b
}

// beginBoard creates the skeleton or refreshes an existing board for a new run.
func beginBoard(path string, rule Rule) (*boardRun, error) {
	run := &boardRun{path: path}
	data, err := os.ReadFile(path)
	logf("board_begin rule=%s path=%q prior=%q err=%v", rule.ID, path, data, err)
	var b *board
	switch {
	case os.IsNotExist(err):
		b = newBoard(boardSection(rule) + "\n")
	case err != nil:
		return nil, fmt.Errorf("read board %s: %w", path, err)
	default:
		run.prior = data
		var parseErr error
		if b, parseErr = parseBoard(data); parseErr != nil {
			// A hand-corrupted board must not block every later run; keeping the
			// whole old content as body loses nothing.
			logf("board_recover rule=%s path=%q err=%q", rule.ID, path, parseErr)
			b = newBoard(boardSection(rule) + "\n" + string(data))
			break
		}
		b.body = refreshSection(b.body, boardSection(rule))
		if prev := b.get(boardVerdict); prev != nil && prev.Kind == yaml.ScalarNode && prev.Value != boardTODO {
			b.setString(boardLastVerdict, prev.Value)
		}
		if b.get(boardPreflight) == nil {
			b.put(boardPreflight, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Style: yaml.FlowStyle})
		}
	}
	b.setString(boardVerdict, boardTODO)
	b.setString(boardSummary, "")
	if b.get(boardLastVerdict) == nil {
		b.setString(boardLastVerdict, "")
	}
	if err := writeBoard(path, b); err != nil {
		return nil, fmt.Errorf("write board %s: %w", path, err)
	}
	return run, nil
}

// restore puts back the pre-run board, because an ERROR verified nothing.
func (r *boardRun) restore() error {
	if r.prior == nil {
		if err := os.Remove(r.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("restore board %s: %w", r.path, err)
		}
		return nil
	}
	if err := writeFileAtomic(r.path, r.prior); err != nil {
		return fmt.Errorf("restore board %s: %w", r.path, err)
	}
	return nil
}

// record stores a preflight-decided outcome so the next run's last_verdict
// reflects it.
func (r *boardRun) record(v Status) error {
	return copyBoardWithVerdict(r.path, r.path, v)
}
