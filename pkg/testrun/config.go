package testrun

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigPath is where the repo config lives, relative to the repo root.
const ConfigPath = ".semaphore/selective.yml"

// DefaultPipelineFile is the pipeline a config applies to when it names none.
const DefaultPipelineFile = ".semaphore/semaphore.yml"

// Test list formats (SEM_SELECTION v1 `format`).
const (
	FormatSpace   = "space"
	FormatNewline = "newline"
	FormatComma   = "comma"
	FormatRegex   = "regex"
)

// Config is a parsed .semaphore/selective.yml (contract §9).
type Config struct {
	Version      string
	PipelineFile string
	Targets      []*Target
	Profiles     []Profile
	// Warnings are non-fatal findings, such as unknown keys.
	Warnings []string
}

// Target is one test job agents can select tests for.
type Target struct {
	ID           string
	Block        string
	Job          string
	Match        []string
	Exclude      []string
	Sources      []string
	StripPrefix  string
	Env          string
	Format       string
	SupportsLine bool
	AcceptsDirs  bool
	WithJobs     []string
	Parallelism  *int
	Line         int
}

// Profile is a named set of extra checks, e.g. lint.
type Profile struct {
	Name    string
	Entries []string
	Rules   []IncludeRule
	Line    int
}

// IncludeRule is a SEM_SELECTION v1 include rule: block and job globs.
type IncludeRule struct {
	Block string `json:"block"`
	Job   string `json:"job,omitempty"`
}

func (r IncludeRule) String() string {
	if r.Job == "" {
		return r.Block
	}
	return r.Block + "/" + r.Job
}

// TargetByID returns the target with the given id, or nil.
func (c *Config) TargetByID(id string) *Target {
	for _, t := range c.Targets {
		if t.ID == id {
			return t
		}
	}
	return nil
}

// ProfileByName returns the profile with the given name, or nil.
func (c *Config) ProfileByName(name string) *Profile {
	for i := range c.Profiles {
		if c.Profiles[i].Name == name {
			return &c.Profiles[i]
		}
	}
	return nil
}

// ProfileNames lists profile names in config order.
func (c *Config) ProfileNames() []string {
	names := make([]string, len(c.Profiles))
	for i, p := range c.Profiles {
		names[i] = p.Name
	}
	return names
}

// IsTest reports whether a repo-relative file is one of the target's tests.
func (t *Target) IsTest(file string) bool {
	if !matchAny(t.Match, file) {
		return false
	}
	return !matchAny(t.Exclude, file)
}

// IsSource reports whether a repo-relative file is one of the target's sources.
func (t *Target) IsSource(file string) bool {
	return matchAny(t.Sources, file)
}

// Owns reports whether a change to file affects what the target runs: its
// tests, its sources, or, when it lists no sources, anything under its
// strip_prefix (the directory the job runs from).
func (t *Target) Owns(file string) bool {
	if matchAny(t.Match, file) || t.IsSource(file) {
		return true
	}
	return len(t.Sources) == 0 && t.StripPrefix != "" && strings.HasPrefix(file, t.StripPrefix)
}

// Strip makes a repo-relative path relative to how the job runs.
func (t *Target) Strip(p string) string {
	return strings.TrimPrefix(p, t.StripPrefix)
}

// Label is "Block / Job", as the text output shows a target's job.
func (t *Target) Label() string { return t.Block + " / " + t.Job }

func matchAny(patterns []string, file string) bool {
	for _, p := range patterns {
		if MatchPath(p, file) {
			return true
		}
	}
	return false
}

var (
	targetIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	envNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

var (
	configKeys  = []string{"version", "pipeline_file", "targets", "profiles"}
	targetKeys  = []string{"id", "block", "job", "match", "exclude", "sources", "strip_prefix", "env", "format", "supports_line", "accepts_dirs", "with_jobs", "parallelism"}
	profileKeys = []string{"block", "job"}
)

// configProblem is one validation finding, tied to a line of the file.
type configProblem struct {
	Line    int    `json:"line"`
	Problem string `json:"problem"`
}

// ParseConfig parses and validates a selective.yml. source names the file in
// error messages. On failure it returns a CONFIG_INVALID error listing every
// problem found.
func ParseConfig(data []byte, source string) (*Config, *Error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		msg := strings.TrimPrefix(err.Error(), "yaml: ")
		msg = yamlLinePrefixRe.ReplaceAllString(msg, "")
		return nil, configInvalid(source, []configProblem{{Line: yamlErrorLine(err), Problem: msg}})
	}
	if len(doc.Content) == 0 {
		return nil, configInvalid(source, []configProblem{{Line: 1, Problem: "the file is empty"}})
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, configInvalid(source, []configProblem{{Line: root.Line, Problem: "the top level must be a mapping with version, targets and profiles"}})
	}

	cfg := &Config{PipelineFile: DefaultPipelineFile}
	var problems []configProblem
	add := func(n *yaml.Node, format string, args ...any) {
		line := 0
		if n != nil {
			line = n.Line
		}
		problems = append(problems, configProblem{Line: line, Problem: fmt.Sprintf(format, args...)})
	}

	fields := mappingFields(root)
	cfg.Warnings = append(cfg.Warnings, unknownKeys(root, configKeys, "")...)

	if v, ok := fields["version"]; ok {
		cfg.Version = strings.TrimSpace(v.Value)
		if cfg.Version != "v1" && cfg.Version != "1" {
			add(v, "version %q is not supported; use version: v1", v.Value)
		}
		cfg.Version = "v1"
	} else {
		cfg.Version = "v1"
		cfg.Warnings = append(cfg.Warnings, source+": no version given, assuming v1")
	}

	if v, ok := fields["pipeline_file"]; ok {
		pf := strings.TrimPrefix(strings.TrimSpace(v.Value), "./")
		pf = strings.TrimPrefix(pf, "/")
		if v.Kind != yaml.ScalarNode || pf == "" {
			add(v, "pipeline_file must be a path such as .semaphore/semaphore.yml")
		} else {
			cfg.PipelineFile = pf
		}
	}

	ids := map[string]int{}
	jobs := map[string]string{}
	if v, ok := fields["targets"]; ok {
		if v.Kind != yaml.SequenceNode {
			add(v, "targets must be a list")
		} else {
			for _, tn := range v.Content {
				t := parseTarget(tn, add, &cfg.Warnings)
				if t == nil {
					continue
				}
				if prev, dup := ids[t.ID]; dup && t.ID != "" {
					add(tn, "target id %q is already used at line %d; ids must be unique", t.ID, prev)
				}
				ids[t.ID] = tn.Line
				key := t.Block + "\x00" + t.Job
				if other, dup := jobs[key]; dup && t.Block != "" && t.Job != "" {
					add(tn, "targets %q and %q both select %s; merge them into one target", other, t.ID, t.Label())
				}
				jobs[key] = t.ID
				cfg.Targets = append(cfg.Targets, t)
			}
		}
	}

	if v, ok := fields["profiles"]; ok {
		if v.Kind != yaml.MappingNode {
			add(v, "profiles must be a mapping from profile name to a list of \"block/job\" entries")
		} else {
			for i := 0; i+1 < len(v.Content); i += 2 {
				name, val := v.Content[i], v.Content[i+1]
				p := Profile{Name: name.Value, Line: name.Line}
				if !targetIDRe.MatchString(p.Name) {
					add(name, "profile name %q must be letters, digits, '.', '_' or '-'", p.Name)
				}
				entries := []*yaml.Node{val}
				if val.Kind == yaml.SequenceNode {
					entries = val.Content
				}
				for _, e := range entries {
					rule, text, ok := parseProfileEntry(e, add)
					if !ok {
						continue
					}
					p.Rules = append(p.Rules, rule)
					p.Entries = append(p.Entries, text)
				}
				if len(p.Rules) == 0 {
					add(val, "profile %q lists no jobs", p.Name)
				}
				cfg.Profiles = append(cfg.Profiles, p)
			}
		}
	}

	_, hasTargets := fields["targets"]
	_, hasProfiles := fields["profiles"]
	if !hasTargets && !hasProfiles {
		add(root, "no targets defined; add at least one entry under targets")
	}

	if len(problems) > 0 {
		return nil, configInvalid(source, problems)
	}
	return cfg, nil
}

func parseTarget(n *yaml.Node, add func(*yaml.Node, string, ...any), warnings *[]string) *Target {
	if n.Kind != yaml.MappingNode {
		add(n, "each target must be a mapping with id, block, job, match and env")
		return nil
	}
	f := mappingFields(n)
	t := &Target{Line: n.Line, Format: FormatSpace}
	t.ID = scalar(f["id"])
	*warnings = append(*warnings, unknownKeys(n, targetKeys, "target "+t.ID+": ")...)

	switch {
	case t.ID == "":
		add(n, "target has no id")
	case !targetIDRe.MatchString(t.ID):
		add(f["id"], "target id %q must be letters, digits, '.', '_' or '-'", t.ID)
	}
	if t.Block = scalar(f["block"]); t.Block == "" {
		add(n, "target %q has no block", t.ID)
	}
	if t.Job = scalar(f["job"]); t.Job == "" {
		add(n, "target %q has no job", t.ID)
	}

	t.Match = stringList(f["match"], add, "match")
	if len(t.Match) == 0 {
		add(n, "target %q has no match patterns; add e.g. match: [\"service/test/**/*_test.exs\"]", t.ID)
	}
	t.Exclude = stringList(f["exclude"], add, "exclude")
	t.Sources = stringList(f["sources"], add, "sources")
	for key, pats := range map[string][]string{"match": t.Match, "exclude": t.Exclude, "sources": t.Sources} {
		for _, p := range pats {
			if !validGlob(p) {
				add(f[key], "target %q: %s pattern %q is not a valid glob", t.ID, key, p)
			}
		}
	}

	if sp := scalar(f["strip_prefix"]); sp != "" {
		sp = strings.TrimPrefix(strings.TrimPrefix(sp, "./"), "/")
		if !strings.HasSuffix(sp, "/") {
			sp += "/"
		}
		t.StripPrefix = sp
	}

	t.Env = scalar(f["env"])
	switch {
	case t.Env == "":
		add(n, "target %q has no env: the env var the job reads the test list from (e.g. TEST_FILE)", t.ID)
	case !envNameRe.MatchString(t.Env):
		add(f["env"], "target %q: env %q is not a valid environment variable name", t.ID, t.Env)
	}

	if v := scalar(f["format"]); v != "" {
		switch v {
		case FormatSpace, FormatNewline, FormatComma, FormatRegex:
			t.Format = v
		default:
			add(f["format"], "target %q: format %q is not one of space, newline, comma, regex", t.ID, v)
		}
	}

	t.SupportsLine = boolField(f["supports_line"], add, t.ID)
	t.AcceptsDirs = boolField(f["accepts_dirs"], add, t.ID)
	t.WithJobs = stringList(f["with_jobs"], add, "with_jobs")

	if v, ok := f["parallelism"]; ok {
		var p int
		if err := v.Decode(&p); err != nil || p < 1 {
			add(v, "target %q: parallelism must be a whole number of at least 1", t.ID)
		} else {
			t.Parallelism = &p
		}
	}
	return t
}

// parseProfileEntry turns "Block/Job", "Block / Job", "Block", or a
// {block, job} mapping into an include rule.
func parseProfileEntry(n *yaml.Node, add func(*yaml.Node, string, ...any)) (IncludeRule, string, bool) {
	switch n.Kind {
	case yaml.ScalarNode:
		text := strings.TrimSpace(n.Value)
		if text == "" {
			add(n, "profile entries must not be empty")
			return IncludeRule{}, "", false
		}
		return ParseProfileEntry(text), text, true
	case yaml.MappingNode:
		f := mappingFields(n)
		rule := IncludeRule{Block: scalar(f["block"]), Job: scalar(f["job"])}
		for _, w := range unknownKeys(n, profileKeys, "") {
			add(n, "profile entry: %s", w)
		}
		if rule.Block == "" {
			add(n, "profile entry has no block")
			return IncludeRule{}, "", false
		}
		return rule, rule.String(), true
	}
	add(n, "profile entries must be \"block/job\" strings")
	return IncludeRule{}, "", false
}

// ParseProfileEntry splits a "Block/Job" profile entry. " / " is preferred
// as the separator when present, so a block name may contain a bare "/" if
// written "Block / Job"; otherwise the first "/" splits. No "/" means the
// whole block. Use the {block, job} mapping form for anything else.
func ParseProfileEntry(text string) IncludeRule {
	if i := strings.Index(text, " / "); i >= 0 {
		return IncludeRule{Block: strings.TrimSpace(text[:i]), Job: strings.TrimSpace(text[i+3:])}
	}
	if i := strings.Index(text, "/"); i >= 0 {
		return IncludeRule{Block: strings.TrimSpace(text[:i]), Job: strings.TrimSpace(text[i+1:])}
	}
	return IncludeRule{Block: text}
}

func configInvalid(source string, problems []configProblem) *Error {
	sort.SliceStable(problems, func(i, j int) bool { return problems[i].Line < problems[j].Line })
	first := problems[0]
	where := source
	if first.Line > 0 {
		where = fmt.Sprintf("%s at line %d", source, first.Line)
	}
	msg := fmt.Sprintf("%s is not valid: %s.", source, first.Problem)
	if len(problems) > 1 {
		msg = fmt.Sprintf("%s is not valid: %s (and %d more problems).", source, first.Problem, len(problems)-1)
	}
	return &Error{
		Code:    CodeConfigInvalid,
		Message: msg,
		Fix:     fmt.Sprintf("Fix %s: %s. Commit and push the fix, then rerun the same command.", where, first.Problem),
		Retry:   RetryAfterFix,
		Details: map[string]any{"file": source, "problems": problems},
	}
}

var (
	yamlLineRe       = regexp.MustCompile(`line (\d+)`)
	yamlLinePrefixRe = regexp.MustCompile(`^line \d+: `)
)

func yamlErrorLine(err error) int {
	m := yamlLineRe.FindStringSubmatch(err.Error())
	if m == nil {
		return 0
	}
	var n int
	fmt.Sscanf(m[1], "%d", &n)
	return n
}

func mappingFields(n *yaml.Node) map[string]*yaml.Node {
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		out[n.Content[i].Value] = n.Content[i+1]
	}
	return out
}

func unknownKeys(n *yaml.Node, known []string, prefix string) []string {
	var out []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		found := false
		for _, kn := range known {
			if k.Value == kn {
				found = true
				break
			}
		}
		if !found {
			out = append(out, fmt.Sprintf("%sunknown key %q at line %d was ignored", prefix, k.Value, k.Line))
		}
	}
	return out
}

func scalar(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return strings.TrimSpace(n.Value)
}

func stringList(n *yaml.Node, add func(*yaml.Node, string, ...any), key string) []string {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		if n.Tag == "!!null" || n.Value == "" {
			return nil
		}
		return []string{n.Value}
	}
	if n.Kind != yaml.SequenceNode {
		add(n, "%s must be a list of strings", key)
		return nil
	}
	var out []string
	for _, e := range n.Content {
		if e.Kind != yaml.ScalarNode || strings.TrimSpace(e.Value) == "" {
			add(e, "%s entries must be non-empty strings", key)
			continue
		}
		out = append(out, strings.TrimSpace(e.Value))
	}
	return out
}

func boolField(n *yaml.Node, add func(*yaml.Node, string, ...any), id string) bool {
	if n == nil {
		return false
	}
	var b bool
	if err := n.Decode(&b); err != nil {
		add(n, "target %q: expected true or false, got %q", id, n.Value)
	}
	return b
}

func validGlob(p string) bool {
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return false
		}
	}
	return true
}
