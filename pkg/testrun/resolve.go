package testrun

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Resolver turns test inputs into per-target selections (contract §3.2).
type Resolver struct {
	Config *Config
	Tree   *Tree
	// CwdRel is the current directory relative to the repo root, with
	// slashes; "" at the root. Relative inputs are tried against it first.
	CwdRel string
	// RepoRoot is the absolute repo root, used to make absolute inputs
	// repo-relative.
	RepoRoot string
	// InWorkTree reports whether a repo-relative path exists in the working
	// tree. Used to tell "not committed" apart from "doesn't exist".
	InWorkTree func(rel string) bool
	// ShortSHA names the commit in notes.
	ShortSHA string

	picks      map[string]*pick
	totalTests map[string]int
}

// pick is what one target will run.
type pick struct {
	target     *Target
	whole      bool
	wholeNote  string
	tests      []string
	seen       map[string]bool
	inputIndex int // first input that selected the target, for stable order
}

// Pick is the resolved selection for one target.
type Pick struct {
	Target *Target
	Whole  bool
	Note   string
	Tests  []string
}

// NormalizeInputs splits and cleans raw inputs. An argument holding several
// paths separated by whitespace or commas (as MCP clients send positional
// args) is split, unless none of its parts looks like a path, in which case
// it is kept whole as a test name. Exact duplicates are removed.
func NormalizeInputs(raw []string) []string {
	var out []string
	seen := map[string]bool{}
	addOne := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, r := range raw {
		r = trimQuotes(strings.TrimSpace(r))
		parts := strings.FieldsFunc(r, func(c rune) bool { return unicode.IsSpace(c) || c == ',' })
		if len(parts) <= 1 {
			addOne(r)
			continue
		}
		pathy := false
		for _, p := range parts {
			if looksLikePath(p) {
				pathy = true
				break
			}
		}
		if !pathy {
			addOne(r)
			continue
		}
		for _, p := range parts {
			addOne(trimQuotes(p))
		}
	}
	return out
}

func looksLikePath(s string) bool {
	return strings.ContainsAny(s, "/.*?[")
}

// trimQuotes removes one pair of matching surrounding quotes, which agents
// sometimes carry over from shell syntax.
func trimQuotes(s string) string {
	if len(s) >= 2 {
		f, l := s[0], s[len(s)-1]
		if (f == '"' || f == '\'' || f == '`') && f == l {
			return strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return s
}

// forbiddenChars are rejected in inputs: test lists end up in env vars that
// tools like make expand (contract §3.2, Appendix A rule 1).
const forbiddenChars = "$`;|&'\"\\"

var lineSuffixRe = regexp.MustCompile(`^(.+?):(\d+)(?::\d+)?$`)

// Resolve resolves every input. Call Picks afterwards for the per-target
// selections.
func (r *Resolver) Resolve(inputs []string) []InputResolution {
	r.init()
	out := make([]InputResolution, 0, len(inputs))
	for i, in := range inputs {
		out = append(out, r.resolveOne(i, in))
	}
	return out
}

func (r *Resolver) init() {
	if r.picks == nil {
		r.picks = map[string]*pick{}
	}
	if r.totalTests == nil {
		r.totalTests = map[string]int{}
		for _, f := range r.Tree.Files() {
			if t := r.testTarget(f); t != nil {
				r.totalTests[t.ID]++
			}
		}
	}
	if r.InWorkTree == nil {
		r.InWorkTree = func(string) bool { return false }
	}
}

func (r *Resolver) resolveOne(idx int, input string) InputResolution {
	res := InputResolution{Input: input, Resolved: []string{}}
	s := input

	if c, bad := forbiddenChar(s); bad {
		res.Resolution = ResRejected
		res.Note = fmt.Sprintf("contains %s, which test inputs can't carry: test lists end up in env vars that tools like make expand", c)
		return res
	}
	if strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		res.Resolution = ResUnsupported
		res.Note = "looks like a test name; running tests by name is not supported yet. Pass the test file, or file:line"
		return res
	}

	p, line := s, 0
	if m := lineSuffixRe.FindStringSubmatch(s); m != nil {
		p = m[1]
		line, _ = strconv.Atoi(m[2])
	}
	wantDir := strings.HasSuffix(p, "/")

	candidates, outside := r.candidates(p)
	if outside != "" {
		res.Resolution = ResUnmatched
		res.Note = outside
		return res
	}

	if IsGlob(p) {
		return r.resolveGlob(idx, res, candidates, line)
	}

	for _, c := range candidates {
		if !wantDir && r.Tree.HasFile(c) {
			return r.resolveFile(idx, res, c, line, c != p)
		}
		if c != "" && r.Tree.HasDir(c) {
			return r.resolveDir(idx, res, c, line, c != strings.TrimSuffix(p, "/"))
		}
	}

	// Service-relative: try each target's strip_prefix.
	if !filepath.IsAbs(p) {
		rel := path.Clean(strings.TrimPrefix(p, "./"))
		hits := map[string]bool{}
		var order []string
		for _, t := range r.Config.Targets {
			if t.StripPrefix == "" {
				continue
			}
			full := path.Join(t.StripPrefix, rel)
			if hits[full] {
				continue
			}
			if (!wantDir && r.Tree.HasFile(full)) || r.Tree.HasDir(full) {
				hits[full] = true
				order = append(order, full)
			}
		}
		switch len(order) {
		case 1:
			full := order[0]
			if r.Tree.HasFile(full) && !wantDir {
				return r.resolveFile(idx, res, full, line, true)
			}
			return r.resolveDir(idx, res, full, line, true)
		case 0:
		default:
			res.Resolution = ResAmbiguous
			res.Note = fmt.Sprintf("matches %d paths relative to different services; pass the repo-relative path", len(order))
			res.Suggestions = order
			return res
		}
	}

	// In the working tree but not in the commit.
	for _, c := range r.notInCommitCandidates(p, candidates) {
		if r.InWorkTree(c) {
			res.Resolution = ResNotInCommit
			res.Note = fmt.Sprintf("%s is in your working tree but not in commit %s; commit and push it first", c, r.ShortSHA)
			return res
		}
	}

	// A bare target id runs that target's whole job.
	if t := r.Config.TargetByID(p); t != nil && line == 0 {
		r.setWhole(idx, t, "target id: runs the whole job")
		res.Resolution = ResMatched
		res.Target = t.ID
		res.Note = fmt.Sprintf("target id: runs the whole %s job", t.Label())
		return res
	}

	res.Suggestions = r.suggest(p)
	if !strings.ContainsAny(p, "/.") {
		res.Resolution = ResUnsupported
		res.Note = "not a path in the commit, and looks like a test name; running tests by name is not supported yet. Pass the test file, or file:line"
		return res
	}
	res.Resolution = ResUnmatched
	res.Note = fmt.Sprintf("no file or directory %s in commit %s", p, r.ShortSHA)
	if len(res.Suggestions) == 0 {
		res.Note += "; run `sem-ai test targets` to see which paths each target accepts"
	}
	return res
}

func forbiddenChar(s string) (string, bool) {
	for _, c := range s {
		if strings.ContainsRune(forbiddenChars, c) {
			return fmt.Sprintf("%q", string(c)), true
		}
		if unicode.IsControl(c) {
			return fmt.Sprintf("a control character (%U)", c), true
		}
	}
	return "", false
}

// candidates returns repo-relative paths to try for p: cwd-relative first,
// then repo-relative. outside is set when p points outside the repo.
func (r *Resolver) candidates(p string) (out []string, outside string) {
	p = strings.TrimSuffix(p, "/")
	if filepath.IsAbs(p) {
		rel, ok := r.repoRel(p)
		if !ok {
			return nil, fmt.Sprintf("%s is outside the repository %s", p, r.RepoRoot)
		}
		return []string{rel}, ""
	}
	seen := map[string]bool{}
	add := func(c string) {
		c = path.Clean(c)
		if c == "." {
			c = ""
		}
		if c == ".." || strings.HasPrefix(c, "../") || seen[c] {
			return
		}
		seen[c] = true
		out = append(out, c)
	}
	if r.CwdRel != "" {
		add(path.Join(r.CwdRel, p))
	}
	add(strings.TrimPrefix(p, "./"))
	if len(out) == 0 {
		return nil, fmt.Sprintf("%s points outside the repository", p)
	}
	return out, ""
}

func (r *Resolver) repoRel(abs string) (string, bool) {
	if r.RepoRoot == "" {
		return "", false
	}
	abs = filepath.Clean(abs)
	try := []string{abs}
	if ev, err := filepath.EvalSymlinks(abs); err == nil {
		try = append(try, ev)
	} else if ev, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		try = append(try, filepath.Join(ev, filepath.Base(abs)))
	}
	roots := []string{r.RepoRoot}
	if ev, err := filepath.EvalSymlinks(r.RepoRoot); err == nil {
		roots = append(roots, ev)
	}
	for _, root := range roots {
		for _, a := range try {
			rel, err := filepath.Rel(root, a)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				rel = filepath.ToSlash(rel)
				if rel == "." {
					rel = ""
				}
				return rel, true
			}
		}
	}
	return "", false
}

func (r *Resolver) notInCommitCandidates(p string, candidates []string) []string {
	out := append([]string{}, candidates...)
	if !filepath.IsAbs(p) {
		rel := path.Clean(strings.TrimPrefix(strings.TrimSuffix(p, "/"), "./"))
		for _, t := range r.Config.Targets {
			if t.StripPrefix != "" {
				out = append(out, path.Join(t.StripPrefix, rel))
			}
		}
	}
	return out
}

// testTarget returns the first target (config order) a file is a test of.
func (r *Resolver) testTarget(file string) *Target {
	for _, t := range r.Config.Targets {
		if t.IsTest(file) {
			return t
		}
	}
	return nil
}

func (r *Resolver) testTargets(file string) []*Target {
	var out []*Target
	for _, t := range r.Config.Targets {
		if t.IsTest(file) {
			out = append(out, t)
		}
	}
	return out
}

func (r *Resolver) sourceTargets(file string) []*Target {
	var out []*Target
	for _, t := range r.Config.Targets {
		if t.IsSource(file) {
			out = append(out, t)
		}
	}
	return out
}

func (r *Resolver) resolveFile(idx int, res InputResolution, file string, line int, moved bool) InputResolution {
	if ts := r.testTargets(file); len(ts) > 0 {
		t := ts[0]
		entry := t.Strip(file)
		res.Resolution = ResMatched
		res.Target = t.ID
		var notes []string
		if moved {
			notes = append(notes, "resolved to "+file)
		}
		if line > 0 {
			if t.SupportsLine {
				entry = fmt.Sprintf("%s:%d", entry, line)
			} else {
				res.Resolution = ResDowngraded
				notes = append(notes, fmt.Sprintf("target %s can't run a single line, so the whole file runs", t.ID))
			}
		}
		if len(ts) > 1 {
			notes = append(notes, fmt.Sprintf("also matched by %s; runs in %s only (first in selective.yml)", targetIDs(ts[1:]), t.ID))
		}
		if bad := r.separatorProblem(t, entry); bad != "" {
			res.Resolution = ResRejected
			res.Note = bad
			res.Target = ""
			return res
		}
		r.add(idx, t, entry)
		res.Resolved = []string{entry}
		res.Note = strings.Join(notes, "; ")
		return res
	}

	if ts := r.sourceTargets(file); len(ts) > 0 {
		for _, t := range ts {
			r.setWhole(idx, t, "a source file was given")
		}
		res.Resolution = ResMappedFromSource
		res.Target = ts[0].ID
		res.Note = fmt.Sprintf("source file: runs the whole %s job", targetLabels(ts))
		if line > 0 {
			res.Note += " (the line number is ignored)"
		}
		return res
	}

	res.Resolution = ResUnmatched
	for _, t := range r.Config.Targets {
		if matchAny(t.Match, file) {
			res.Note = fmt.Sprintf("%s is excluded from target %s by selective.yml", file, t.ID)
			return res
		}
	}
	res.Note = fmt.Sprintf("%s is in the commit but is not a test or source file of any target", file)
	res.Suggestions = r.suggest(file)
	return res
}

func (r *Resolver) resolveDir(idx int, res InputResolution, dir string, line int, moved bool) InputResolution {
	byTarget := map[string][]string{}
	var order []*Target
	for _, f := range r.Tree.FilesUnder(dir) {
		t := r.testTarget(f)
		if t == nil {
			continue
		}
		if _, ok := byTarget[t.ID]; !ok {
			order = append(order, t)
		}
		byTarget[t.ID] = append(byTarget[t.ID], f)
	}

	var notes []string
	if moved {
		notes = append(notes, "resolved to "+dir+"/")
	}
	if line > 0 {
		notes = append(notes, "line number ignored for a directory")
	}

	if len(order) == 0 {
		// No tests under it: maybe sources.
		var srcTargets []*Target
		seen := map[string]bool{}
		for _, f := range r.Tree.FilesUnder(dir) {
			for _, t := range r.sourceTargets(f) {
				if !seen[t.ID] {
					seen[t.ID] = true
					srcTargets = append(srcTargets, t)
				}
			}
		}
		if len(srcTargets) > 0 {
			for _, t := range srcTargets {
				r.setWhole(idx, t, "a source directory was given")
			}
			res.Resolution = ResMappedFromSource
			res.Target = srcTargets[0].ID
			res.Note = strings.Join(append(notes, fmt.Sprintf("source directory: runs the whole %s job", targetLabels(srcTargets))), "; ")
			return res
		}
		res.Resolution = ResUnmatched
		res.Note = strings.Join(append(notes, fmt.Sprintf("directory %s has no test files of any target", dir)), "; ")
		res.Suggestions = r.suggest(dir)
		return res
	}

	res.Resolution = ResMatched
	res.Target = order[0].ID
	for _, t := range order {
		files := byTarget[t.ID]
		switch {
		case len(files) == r.totalTests[t.ID]:
			r.setWhole(idx, t, "a directory covering all its tests was given")
			notes = append(notes, fmt.Sprintf("covers all tests of %s: runs its whole job", t.ID))
		case t.AcceptsDirs && strings.HasPrefix(dir+"/", t.StripPrefix) && t.Strip(dir+"/") != "":
			entry := strings.TrimSuffix(t.Strip(dir+"/"), "/")
			if bad := r.separatorProblem(t, entry); bad != "" {
				r.expandInto(idx, t, files, &res)
				continue
			}
			r.add(idx, t, entry)
			res.Resolved = append(res.Resolved, entry)
		default:
			r.expandInto(idx, t, files, &res)
			notes = append(notes, fmt.Sprintf("expanded to %d test files of %s", len(files), t.ID))
		}
	}
	if len(order) > 1 {
		notes = append(notes, "spans targets "+targetIDs(order))
	}
	res.Note = strings.Join(notes, "; ")
	return res
}

func (r *Resolver) expandInto(idx int, t *Target, files []string, res *InputResolution) {
	res.Resolution = ResExpanded
	for _, f := range files {
		e := t.Strip(f)
		if r.separatorProblem(t, e) != "" {
			continue
		}
		r.add(idx, t, e)
		res.Resolved = append(res.Resolved, e)
	}
}

func (r *Resolver) resolveGlob(idx int, res InputResolution, candidates []string, line int) InputResolution {
	var files []string
	var used string
	for _, c := range candidates {
		if files = r.Tree.Glob(c); len(files) > 0 {
			used = c
			break
		}
	}
	if len(files) == 0 {
		// Service-relative.
		type hit struct {
			pattern string
			files   []string
		}
		var hits []hit
		seen := map[string]bool{}
		rel := strings.TrimPrefix(candidates[len(candidates)-1], "./")
		for _, t := range r.Config.Targets {
			if t.StripPrefix == "" || seen[t.StripPrefix] {
				continue
			}
			seen[t.StripPrefix] = true
			pat := path.Join(t.StripPrefix, rel)
			if fs := r.Tree.Glob(pat); len(fs) > 0 {
				hits = append(hits, hit{pat, fs})
			}
		}
		switch len(hits) {
		case 0:
			res.Resolution = ResUnmatched
			res.Note = fmt.Sprintf("glob matches no files in commit %s", r.ShortSHA)
			return res
		case 1:
			files, used = hits[0].files, hits[0].pattern
		default:
			res.Resolution = ResAmbiguous
			res.Note = "glob matches files relative to several services; pass a repo-relative glob"
			for _, h := range hits {
				res.Suggestions = append(res.Suggestions, h.pattern)
			}
			return res
		}
	}

	var notes []string
	if used != res.Input {
		notes = append(notes, "resolved to "+used)
	}
	if line > 0 {
		notes = append(notes, "line number ignored for a glob")
	}

	byTarget := map[string][]string{}
	var order []*Target
	var srcTargets []*Target
	srcSeen := map[string]bool{}
	for _, f := range files {
		if t := r.testTarget(f); t != nil {
			if _, ok := byTarget[t.ID]; !ok {
				order = append(order, t)
			}
			byTarget[t.ID] = append(byTarget[t.ID], f)
			continue
		}
		for _, t := range r.sourceTargets(f) {
			if !srcSeen[t.ID] {
				srcSeen[t.ID] = true
				srcTargets = append(srcTargets, t)
			}
		}
	}

	if len(order) == 0 {
		if len(srcTargets) > 0 {
			for _, t := range srcTargets {
				r.setWhole(idx, t, "source files were given")
			}
			res.Resolution = ResMappedFromSource
			res.Target = srcTargets[0].ID
			res.Note = strings.Join(append(notes, fmt.Sprintf("source files: runs the whole %s job", targetLabels(srcTargets))), "; ")
			return res
		}
		res.Resolution = ResUnmatched
		res.Note = strings.Join(append(notes, fmt.Sprintf("glob matches %d files, but none is a test or source file of any target", len(files))), "; ")
		return res
	}

	res.Resolution = ResExpanded
	res.Target = order[0].ID
	for _, t := range order {
		fs := byTarget[t.ID]
		if len(fs) == r.totalTests[t.ID] {
			r.setWhole(idx, t, "a glob covering all its tests was given")
			notes = append(notes, fmt.Sprintf("covers all tests of %s: runs its whole job", t.ID))
			continue
		}
		r.expandInto(idx, t, fs, &res)
	}
	notes = append(notes, fmt.Sprintf("%d test files", len(res.Resolved)))
	if len(order) > 1 {
		notes = append(notes, "spans targets "+targetIDs(order))
	}
	res.Resolution = ResExpanded
	res.Note = strings.Join(notes, "; ")
	return res
}

// separatorProblem reports an entry the target's list format can't carry.
func (r *Resolver) separatorProblem(t *Target, entry string) string {
	switch t.Format {
	case FormatSpace, "":
		if strings.ContainsAny(entry, " \t") {
			return fmt.Sprintf("contains a space, which target %s's space-separated list can't carry", t.ID)
		}
	case FormatComma:
		if strings.Contains(entry, ",") {
			return fmt.Sprintf("contains a comma, which target %s's comma-separated list can't carry", t.ID)
		}
	}
	return ""
}

func (r *Resolver) pickFor(idx int, t *Target) *pick {
	p, ok := r.picks[t.ID]
	if !ok {
		p = &pick{target: t, seen: map[string]bool{}, inputIndex: idx}
		r.picks[t.ID] = p
	}
	return p
}

func (r *Resolver) add(idx int, t *Target, entry string) {
	p := r.pickFor(idx, t)
	if p.seen[entry] {
		return
	}
	p.seen[entry] = true
	p.tests = append(p.tests, entry)
}

func (r *Resolver) setWhole(idx int, t *Target, why string) {
	p := r.pickFor(idx, t)
	if !p.whole {
		p.whole = true
		p.wholeNote = why
	}
}

// Picks returns the per-target selections, in config order. A target with a
// whole-job input runs its whole job, whatever files were also given.
func (r *Resolver) Picks() []Pick {
	var out []Pick
	for _, t := range r.Config.Targets {
		p, ok := r.picks[t.ID]
		if !ok {
			continue
		}
		pk := Pick{Target: t, Whole: p.whole}
		if p.whole {
			pk.Note = "whole job: " + p.wholeNote
		} else {
			pk.Tests = dedupeLines(p.tests)
		}
		out = append(out, pk)
	}
	return out
}

// dedupeLines drops "file:N" entries when the whole file is also selected.
func dedupeLines(tests []string) []string {
	whole := map[string]bool{}
	for _, e := range tests {
		if lineSuffixRe.FindStringSubmatch(e) == nil {
			whole[e] = true
		}
	}
	out := make([]string, 0, len(tests))
	for _, e := range tests {
		if m := lineSuffixRe.FindStringSubmatch(e); m != nil && whole[m[1]] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// ChangedFile is one file a branch changed.
type ChangedFile struct {
	Path    string
	Deleted bool
}

// ResolveChanged maps the branch's changed files to targets (contract §3.3):
// changed tests run directly, changed sources run their targets' whole jobs.
// It returns one InputResolution per file that maps, and the files that
// don't.
func (r *Resolver) ResolveChanged(changed []ChangedFile) (mapped []InputResolution, unmapped []string) {
	r.init()
	base := len(r.picks) + 1000 // after explicit inputs in ordering
	for i, cf := range changed {
		idx := base + i
		res := InputResolution{Input: cf.Path, Resolved: []string{}}
		if !cf.Deleted {
			if t := r.testTarget(cf.Path); t != nil {
				entry := t.Strip(cf.Path)
				if r.separatorProblem(t, entry) == "" {
					r.add(idx, t, entry)
					res.Resolution = ResMatched
					res.Resolved = []string{entry}
					res.Target = t.ID
					res.Note = "changed test file"
					mapped = append(mapped, res)
					continue
				}
			}
		}
		if ts := r.sourceTargets(cf.Path); len(ts) > 0 {
			for _, t := range ts {
				r.setWhole(idx, t, "changed source files")
			}
			res.Resolution = ResMappedFromSource
			res.Target = ts[0].ID
			verb := "changed"
			if cf.Deleted {
				verb = "deleted"
			}
			res.Note = fmt.Sprintf("%s source file: runs the whole %s job", verb, targetLabels(ts))
			mapped = append(mapped, res)
			continue
		}
		unmapped = append(unmapped, cf.Path)
	}
	return mapped, unmapped
}

// suggest returns up to three test files close to p.
func (r *Resolver) suggest(p string) []string {
	p = strings.Trim(p, "/")
	base := path.Base(p)
	// Near-miss names are only suggested from the same service: a
	// similarly named test elsewhere in a monorepo is noise. The service is
	// the target whose strip_prefix the path starts with, or its top-level
	// directory. Service-relative paths have no scope.
	scope := ""
	for _, t := range r.Config.Targets {
		if t.StripPrefix != "" && strings.HasPrefix(p+"/", t.StripPrefix) {
			scope = t.StripPrefix
			break
		}
	}
	if seg, _, ok := strings.Cut(p, "/"); scope == "" && ok && r.Tree.HasDir(seg) {
		scope = seg + "/"
	}
	type scored struct {
		f string
		d int
	}
	var exact, near []scored
	for _, f := range r.Tree.Files() {
		if r.testTarget(f) == nil {
			continue
		}
		fb := path.Base(f)
		if fb == base {
			exact = append(exact, scored{f, levenshtein(p, f)})
			continue
		}
		if scope != "" && !strings.HasPrefix(f, scope) {
			continue
		}
		// Close on what tells test files apart (foo in foo_test.exs), or a
		// single typo anywhere in the name (actions_tst.exs).
		stem, fstem := testStem(base), testStem(fb)
		d := min(levenshtein(stem, fstem), levenshtein(base, fb))
		if d <= max(len(stem), 3)/3 || d <= 1 {
			near = append(near, scored{f, d*100 + levenshtein(p, f)})
		}
	}
	sort.SliceStable(exact, func(i, j int) bool { return exact[i].d < exact[j].d })
	sort.SliceStable(near, func(i, j int) bool { return near[i].d < near[j].d })
	var out []string
	for _, s := range append(exact, near...) {
		if len(out) == 3 {
			break
		}
		out = append(out, s.f)
	}
	return out
}

func targetIDs(ts []*Target) string {
	ids := make([]string, len(ts))
	for i, t := range ts {
		ids[i] = t.ID
	}
	return strings.Join(ids, ", ")
}

func targetLabels(ts []*Target) string {
	ls := make([]string, len(ts))
	for i, t := range ts {
		ls[i] = fmt.Sprintf("%s (%s)", t.ID, t.Label())
	}
	return strings.Join(ls, ", ")
}

// testStem strips the extension and test affixes from a file name, so that
// near-miss names are compared on what tells them apart: "foo" for
// foo_test.exs, foo.test.ts, test_foo.py or foo_spec.rb.
func testStem(name string) string {
	if i := strings.Index(name, "."); i > 0 {
		name = name[:i]
	}
	for _, suf := range []string{"_test", "_spec", "Test", "Spec"} {
		name = strings.TrimSuffix(name, suf)
	}
	return strings.TrimPrefix(name, "test_")
}
