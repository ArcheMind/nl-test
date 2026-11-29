package nltest

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const ProtocolVersion = "1"

// IsolationMode controls the workspace isolation for a test.
type IsolationMode string

const (
	IsolationReadOnly IsolationMode = "readonly"
	IsolationWorktree IsolationMode = "worktree"
	IsolationTempDir  IsolationMode = "tempdir"
)

// BoxMode declares whether a test is black-box or white-box.
type BoxMode string

const (
	BoxBlack BoxMode = "blackbox"
	BoxWhite BoxMode = "whitebox"
)

// JudgmentMode controls how an agent evaluates a test.
type JudgmentMode string

const (
	JudgmentBoolean JudgmentMode = "boolean"
	JudgmentRubric  JudgmentMode = "rubric"
)

// PreflightAction defines what happens on preflight exit 0 or non-zero.
type PreflightAction string

const (
	PreflightContinue PreflightAction = "continue"
	PreflightPass     PreflightAction = "pass"
	PreflightFail     PreflightAction = "fail"
)

// Preflight configures an optional deterministic shell command before agent execution.
type Preflight struct {
	Run       string          `yaml:"run" json:"run"`
	IfExit0   PreflightAction `yaml:"if_exit_0" json:"if_exit_0,omitempty"`
	IfNonZero PreflightAction `yaml:"if_nonzero" json:"if_nonzero,omitempty"`
}

// UnmarshalYAML allows preflight to be specified as a plain string or an object.
func (p *Preflight) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		p.Run = strings.TrimSpace(value.Value)
		p.IfExit0 = PreflightContinue
		p.IfNonZero = PreflightFail
		return nil
	}
	type rawPreflight Preflight
	var raw rawPreflight
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*p = Preflight(raw)
	if p.IfExit0 == "" {
		p.IfExit0 = PreflightContinue
	}
	if p.IfNonZero == "" {
		p.IfNonZero = PreflightFail
	}
	return nil
}

// Criterion defines one weighted scoring dimension in rubric judgment mode.
type Criterion struct {
	Name   string `yaml:"name" json:"name"`
	Weight int    `yaml:"weight" json:"weight"`
	Desc   string `yaml:"desc" json:"desc"`
}

// Origin traces why a test exists via its date, reference (issue/PR/doc), and quote.
// The causal chain to the root interest is expressed by the directory hierarchy.
type Origin struct {
	Date  string `yaml:"date" json:"date,omitempty"`
	Ref   string `yaml:"ref" json:"ref,omitempty"`
	Quote string `yaml:"quote" json:"quote,omitempty"`
}

// UnmarshalYAML allows origin to be specified as a plain string or a structured object.
func (o *Origin) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		o.Quote = strings.TrimSpace(value.Value)
		return nil
	}
	type rawOrigin Origin
	var raw rawOrigin
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*o = Origin(raw)
	return nil
}

// Judgment configures boolean vs rubric evaluation and multi-run aggregation.
type Judgment struct {
	Mode        JudgmentMode `yaml:"mode" json:"mode,omitempty"`
	MinScore    int          `yaml:"min_score" json:"min_score,omitempty"`
	Runs        int          `yaml:"runs" json:"runs,omitempty"`
	Aggregation string       `yaml:"aggregation" json:"aggregation,omitempty"`
	Criteria    []Criterion  `yaml:"criteria" json:"criteria,omitempty"`
}

// Defaults defines suite-wide default settings inherited by tests.
type Defaults struct {
	Agent     string        `yaml:"agent" json:"agent,omitempty"`
	Model     string        `yaml:"model" json:"model,omitempty"`
	Mode      string        `yaml:"mode" json:"mode,omitempty"`
	Box       BoxMode       `yaml:"box" json:"box,omitempty"`
	Isolation IsolationMode `yaml:"isolation" json:"isolation,omitempty"`
	Timeout   time.Duration `yaml:"timeout" json:"timeout,omitempty"`
	Origin    *Origin       `yaml:"origin" json:"origin,omitempty"`
	Watch     []string      `yaml:"watch" json:"watch,omitempty"`
	Ignore    []string      `yaml:"ignore" json:"ignore,omitempty"`
	Context   []string      `yaml:"context" json:"context,omitempty"`
}

// Suite is the top-level YAML document structure.
type Suite struct {
	Version  string   `yaml:"version" json:"version"`
	Defaults Defaults `yaml:"defaults" json:"defaults,omitempty"`
	Tests    []Rule   `yaml:"tests" json:"tests"`
}

// Rule defines one natural-language test specification loaded from YAML.
type Rule struct {
	ID            string        `yaml:"id" json:"id"`
	Title         string        `yaml:"title" json:"title"`
	Path          string        `yaml:"-" json:"path"`
	Meta          bool          `yaml:"-" json:"meta,omitempty"`
	MetaFiles     []string      `yaml:"-" json:"meta_files,omitempty"`
	GoalChain     []string      `yaml:"-" json:"goal_chain,omitempty"`
	Origin        *Origin       `yaml:"origin" json:"origin,omitempty"`
	Watch         []string      `yaml:"watch" json:"watch"`
	Ignore        []string      `yaml:"ignore" json:"ignore,omitempty"`
	Context       []string      `yaml:"context" json:"context,omitempty"`
	Spec          string        `yaml:"spec" json:"spec,omitempty"`
	SpecFile      string        `yaml:"spec_file" json:"spec_file,omitempty"`
	Agent         string        `yaml:"agent" json:"agent,omitempty"`
	Model         string        `yaml:"model" json:"model,omitempty"`
	Mode          string        `yaml:"mode" json:"mode,omitempty"`
	Box           BoxMode       `yaml:"box" json:"box"`
	Isolation     IsolationMode `yaml:"isolation" json:"isolation,omitempty"`
	ParallelGroup string        `yaml:"parallel_group" json:"parallel_group,omitempty"`
	DependsOn     []string      `yaml:"depends_on" json:"depends_on,omitempty"`
	Timeout       time.Duration `yaml:"timeout" json:"timeout,omitempty"`
	Preflight     *Preflight    `yaml:"preflight" json:"preflight,omitempty"`
	Judgment      Judgment      `yaml:"judgment" json:"judgment,omitempty"`

	Body        string `yaml:"-" json:"-"`
	RawChecksum string `yaml:"-" json:"-"`
}

// IsPreflightOnly reports true when preflight resolves both exit-0 and non-zero
// outcomes without continuing to an AI agent.
func (r Rule) IsPreflightOnly() bool {
	return r.Preflight != nil &&
		(r.Preflight.IfExit0 == PreflightPass || r.Preflight.IfExit0 == PreflightFail) &&
		(r.Preflight.IfNonZero == PreflightPass || r.Preflight.IfNonZero == PreflightFail)
}

// LoadRules loads all YAML test suites from dir, sorted by rule ID.
func LoadRules(dir string) ([]Rule, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat rules dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("rules path %s is not a directory", dir)
	}

	var rules []Rule
	seen := make(map[string]string)
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") && path != dir {
				return filepath.SkipDir
			}
			return nil
		}
		lower := strings.ToLower(entry.Name())
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			return nil
		}
		loaded, err := ParseSuiteFile(path)
		if err != nil {
			return err
		}
		var chain []string
		if rel, err := filepath.Rel(dir, path); err == nil {
			if dirPart := filepath.ToSlash(filepath.Dir(rel)); dirPart != "." && dirPart != "" {
				chain = strings.Split(dirPart, "/")
			}
		}
		for _, rule := range loaded {
			if prev, ok := seen[rule.ID]; ok {
				return fmt.Errorf("duplicate rule id %q in %s and %s", rule.ID, prev, path)
			}
			rule.Meta = entry.Name() == "meta.nltest.yaml"
			rule.GoalChain = chain
			rule.RawChecksum = computeRuleChecksum(rule)
			seen[rule.ID] = path
			rules = append(rules, rule)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range rules {
		if !rules[i].Meta {
			continue
		}
		scope := filepath.Dir(rules[i].Path)
		checksums := rules[i].RawChecksum
		seenFiles := make(map[string]bool)
		for _, target := range rules {
			if target.Meta {
				continue
			}
			rel, err := filepath.Rel(scope, target.Path)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				checksums += target.RawChecksum
				if !seenFiles[target.Path] {
					rules[i].MetaFiles = append(rules[i].MetaFiles, target.Path)
					seenFiles[target.Path] = true
				}
			}
		}
		sort.Strings(rules[i].MetaFiles)
		rules[i].RawChecksum = sha256Hex([]byte(checksums))
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].ID < rules[j].ID })
	return rules, nil
}

// ParseSuiteFile parses a YAML suite file into normalized Rule entries.
func ParseSuiteFile(path string) ([]Rule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read suite %s: %w", path, err)
	}
	var suite Suite
	if err := yaml.Unmarshal(data, &suite); err != nil {
		return nil, fmt.Errorf("parse YAML suite %s: %w", path, err)
	}
	if suite.Version != "" && suite.Version != ProtocolVersion {
		return nil, fmt.Errorf("unsupported protocol version %q in %s (expected %q)", suite.Version, path, ProtocolVersion)
	}
	if len(suite.Tests) == 0 {
		return nil, fmt.Errorf("suite %s contains no tests", path)
	}

	out := make([]Rule, 0, len(suite.Tests))
	for i, rule := range suite.Tests {
		if strings.TrimSpace(rule.ID) == "" {
			return nil, fmt.Errorf("test #%d in %s is missing required field 'id'", i+1, path)
		}
		if rule.Spec != "" && rule.SpecFile != "" {
			return nil, fmt.Errorf("test %q in %s cannot set both 'spec' and 'spec_file'", rule.ID, path)
		}

		body := strings.TrimSpace(rule.Spec)
		if rule.SpecFile != "" {
			specBytes, err := os.ReadFile(rule.SpecFile)
			if err != nil {
				return nil, fmt.Errorf("read spec_file %q for test %q: %w", rule.SpecFile, rule.ID, err)
			}
			body = strings.TrimSpace(string(specBytes))
		}
		if body == "" && !rule.IsPreflightOnly() {
			return nil, fmt.Errorf("test %q in %s has empty 'spec'", rule.ID, path)
		}

		if rule.Title == "" {
			rule.Title = rule.ID
		}
		if len(rule.Watch) == 0 {
			if len(suite.Defaults.Watch) > 0 {
				rule.Watch = append([]string(nil), suite.Defaults.Watch...)
			} else {
				rule.Watch = []string{"**"}
			}
		}
		if len(suite.Defaults.Ignore) > 0 {
			rule.Ignore = append(append([]string(nil), suite.Defaults.Ignore...), rule.Ignore...)
		}
		if len(suite.Defaults.Context) > 0 {
			rule.Context = append(append([]string(nil), suite.Defaults.Context...), rule.Context...)
		}
		if rule.Agent == "" {
			rule.Agent = suite.Defaults.Agent
		}
		if rule.Model == "" {
			rule.Model = suite.Defaults.Model
		}
		if rule.Mode == "" {
			rule.Mode = suite.Defaults.Mode
		}
		if rule.Box == "" {
			rule.Box = suite.Defaults.Box
		}
		switch rule.Box {
		case BoxBlack, BoxWhite:
		case "":
			return nil, fmt.Errorf("test %q in %s is missing required field 'box' (blackbox | whitebox)", rule.ID, path)
		default:
			return nil, fmt.Errorf("test %q in %s has invalid box %q (want blackbox | whitebox)", rule.ID, path, rule.Box)
		}
		if rule.Isolation == "" {
			rule.Isolation = suite.Defaults.Isolation
		}
		if rule.Isolation == "" {
			rule.Isolation = IsolationReadOnly
		}
		switch rule.Isolation {
		case IsolationReadOnly, IsolationWorktree, IsolationTempDir:
		default:
			return nil, fmt.Errorf("test %q in %s has invalid isolation %q", rule.ID, path, rule.Isolation)
		}
		if rule.Timeout <= 0 {
			rule.Timeout = suite.Defaults.Timeout
		}
		if suite.Defaults.Origin != nil {
			if rule.Origin == nil {
				copied := *suite.Defaults.Origin
				rule.Origin = &copied
			} else {
				if rule.Origin.Date == "" {
					rule.Origin.Date = suite.Defaults.Origin.Date
				}
				if rule.Origin.Ref == "" {
					rule.Origin.Ref = suite.Defaults.Origin.Ref
				}
				if rule.Origin.Quote == "" {
					rule.Origin.Quote = suite.Defaults.Origin.Quote
				}
			}
		}

		if rule.Judgment.Mode == "" {
			rule.Judgment.Mode = JudgmentBoolean
		}
		switch rule.Judgment.Mode {
		case JudgmentBoolean:
			if rule.Judgment.Aggregation == "" {
				rule.Judgment.Aggregation = "majority"
			}
		case JudgmentRubric:
			if rule.Judgment.MinScore == 0 {
				rule.Judgment.MinScore = 80
			}
			if rule.Judgment.Aggregation == "" {
				rule.Judgment.Aggregation = "median"
			}
			if len(rule.Judgment.Criteria) == 0 {
				return nil, fmt.Errorf("test %q in %s uses rubric mode without criteria", rule.ID, path)
			}
		default:
			return nil, fmt.Errorf("test %q in %s has invalid judgment mode %q", rule.ID, path, rule.Judgment.Mode)
		}
		if rule.Judgment.Runs <= 0 {
			rule.Judgment.Runs = 1
		}

		rule.Path = filepath.ToSlash(path)
		rule.Body = body
		rule.RawChecksum = computeRuleChecksum(rule)
		out = append(out, rule)
	}
	return out, nil
}

func computeRuleChecksum(rule Rule) string {
	canon, _ := yaml.Marshal(struct {
		ID        string        `yaml:"id"`
		GoalChain []string      `yaml:"goal_chain"`
		Origin    *Origin       `yaml:"origin"`
		Watch     []string      `yaml:"watch"`
		Ignore    []string      `yaml:"ignore"`
		Context   []string      `yaml:"context"`
		Box       BoxMode       `yaml:"box"`
		Isolation IsolationMode `yaml:"isolation"`
		Preflight *Preflight    `yaml:"preflight"`
		Judgment  Judgment      `yaml:"judgment"`
		Body      string        `yaml:"body"`
	}{
		ID:        rule.ID,
		GoalChain: rule.GoalChain,
		Origin:    rule.Origin,
		Watch:     rule.Watch,
		Ignore:    rule.Ignore,
		Context:   rule.Context,
		Box:       rule.Box,
		Isolation: rule.Isolation,
		Preflight: rule.Preflight,
		Judgment:  rule.Judgment,
		Body:      rule.Body,
	})
	return sha256Hex(canon)
}
