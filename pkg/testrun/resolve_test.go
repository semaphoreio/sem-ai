package testrun

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// sampleFiles is a small tree laid out like the semaphore monorepo.
var sampleFiles = []string{
	".semaphore/semaphore.yml",
	".semaphore/selective.yml",
	"plumber/ppl/mix.exs",
	"plumber/ppl/lib/ppl/actions.ex",
	"plumber/ppl/lib/ppl/ppls/model/ppls.ex",
	"plumber/ppl/test/test_helper.exs",
	"plumber/ppl/test/support/factory.ex",
	"plumber/ppl/test/actions_test.exs",
	"plumber/ppl/test/foo_test.exs",
	"plumber/ppl/test/ppls/model/ppls_queries_test.exs",
	"plumber/ppl/test/ppls/model/triggerer_test.exs",
	"plumber/ppl/test/ppl_blocks/block_test.exs",
	"front/lib/front/models/user.ex",
	"front/assets/js/app.js",
	"front/test/test_helper.exs",
	"front/test/foo_test.exs",
	"front/test/front/models/user_test.exs",
	"front/test/front_web/controllers/project_controller_test.exs",
	"front/test/browser/login_test.exs",
	"guard/lib/guard.ex",
	"guard/test/guard_test.exs",
	"guard/test/api/org_test.exs",
	"docs/README.md",
	"docs/guide/intro.md",
}

func loadSampleConfig(t *testing.T) *Config {
	t.Helper()
	data, err := os.ReadFile("testdata/selective.yml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, cerr := ParseConfig(data, ConfigPath)
	if cerr != nil {
		t.Fatalf("sample config invalid: %v %v", cerr, cerr.Details)
	}
	return cfg
}

func loadSamplePipeline(t *testing.T) *Pipeline {
	t.Helper()
	data, err := os.ReadFile("testdata/semaphore.yml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParsePipeline(data)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newSampleResolver(t *testing.T, cwd string, inWorkTree ...string) *Resolver {
	wt := map[string]bool{}
	for _, p := range inWorkTree {
		wt[p] = true
	}
	return &Resolver{
		Config:     loadSampleConfig(t),
		Tree:       NewTree(sampleFiles),
		CwdRel:     cwd,
		RepoRoot:   "/home/me/semaphore",
		ShortSHA:   "3f2a1c9",
		InWorkTree: func(rel string) bool { return wt[rel] },
	}
}

func TestResolveInputs(t *testing.T) {
	cases := []struct {
		name        string
		cwd         string
		input       string
		inWorkTree  []string
		resolution  string
		target      string
		resolved    []string
		noteHas     string
		suggestions []string
	}{
		{name: "repo-relative", input: "plumber/ppl/test/actions_test.exs", resolution: ResMatched, target: "ppl", resolved: []string{"test/actions_test.exs"}},
		{name: "dot-slash and dot-dot are cleaned", input: "./plumber/ppl/test/../test/actions_test.exs", resolution: ResMatched, target: "ppl", resolved: []string{"test/actions_test.exs"}},
		{name: "absolute path in repo", input: "/home/me/semaphore/front/test/front/models/user_test.exs", resolution: ResMatched, target: "front", resolved: []string{"test/front/models/user_test.exs"}},
		{name: "absolute path outside repo", input: "/etc/passwd", resolution: ResUnmatched, noteHas: "outside the repository"},
		{name: "service-relative, one hit", input: "test/ppls/model/triggerer_test.exs", resolution: ResMatched, target: "ppl", resolved: []string{"test/ppls/model/triggerer_test.exs"}, noteHas: "resolved to plumber/ppl/test/ppls/model/triggerer_test.exs"},
		{name: "service-relative, several hits", input: "test/foo_test.exs", resolution: ResAmbiguous, suggestions: []string{"plumber/ppl/test/foo_test.exs", "front/test/foo_test.exs"}},
		{name: "cwd-relative wins over service-relative", cwd: "front", input: "test/foo_test.exs", resolution: ResMatched, target: "front", resolved: []string{"test/foo_test.exs"}},
		{name: "cwd-relative inside a service", cwd: "plumber/ppl", input: "test/actions_test.exs", resolution: ResMatched, target: "ppl", resolved: []string{"test/actions_test.exs"}},
		{name: "cwd-relative with dot-dot", cwd: "plumber/ppl/test/ppls", input: "../actions_test.exs", resolution: ResMatched, target: "ppl", resolved: []string{"test/actions_test.exs"}},
		{name: "path:line kept when supported", input: "front/test/front/models/user_test.exs:42", resolution: ResMatched, target: "front", resolved: []string{"test/front/models/user_test.exs:42"}},
		{name: "path:line:col keeps the line", input: "plumber/ppl/test/actions_test.exs:42:7", resolution: ResMatched, target: "ppl", resolved: []string{"test/actions_test.exs:42"}},
		{name: "path:line downgraded", input: "guard/test/guard_test.exs:10", resolution: ResDowngraded, target: "guard", resolved: []string{"test/guard_test.exs"}, noteHas: "can't run a single line"},
		{name: "service-relative path:line", input: "test/ppl_blocks/block_test.exs:7", resolution: ResMatched, target: "ppl", resolved: []string{"test/ppl_blocks/block_test.exs:7"}},
		{name: "directory passed through", input: "plumber/ppl/test/ppls/", resolution: ResMatched, target: "ppl", resolved: []string{"test/ppls"}},
		{name: "service-relative directory", input: "test/ppl_blocks", resolution: ResMatched, target: "ppl", resolved: []string{"test/ppl_blocks"}, noteHas: "resolved to plumber/ppl/test/ppl_blocks/"},
		{name: "directory expanded when the target takes no dirs", input: "guard/test/api", resolution: ResExpanded, target: "guard", resolved: []string{"test/api/org_test.exs"}},
		{name: "directory covering a whole target", input: "guard/test", resolution: ResMatched, target: "guard", resolved: []string{}, noteHas: "covers all tests of guard"},
		{name: "directory without tests but with sources", input: "plumber/ppl/lib", resolution: ResMappedFromSource, target: "ppl", noteHas: "whole ppl"},
		{name: "directory with nothing", input: "docs/guide", resolution: ResUnmatched, noteHas: "no test files"},
		{name: "glob expanded", input: "front/test/front*/**/*_test.exs", resolution: ResExpanded, target: "front", resolved: []string{"test/front/models/user_test.exs", "test/front_web/controllers/project_controller_test.exs"}},
		{name: "service-relative glob", input: "test/ppls/**/*_test.exs", resolution: ResExpanded, target: "ppl", resolved: []string{"test/ppls/model/ppls_queries_test.exs", "test/ppls/model/triggerer_test.exs"}},
		{name: "ambiguous service-relative glob", input: "test/**/foo_test.exs", resolution: ResAmbiguous, suggestions: []string{"plumber/ppl/test/**/foo_test.exs", "front/test/**/foo_test.exs"}},
		{name: "glob matching nothing", input: "front/test/**/*_live_test.exs", resolution: ResUnmatched, noteHas: "matches no files"},
		{name: "source file", input: "plumber/ppl/lib/ppl/actions.ex", resolution: ResMappedFromSource, target: "ppl", noteHas: "whole ppl (Ppl: QA / Test) job"},
		{name: "excluded test", input: "front/test/browser/login_test.exs", resolution: ResUnmatched, noteHas: "excluded from target front"},
		{name: "file that is neither test nor source", input: "plumber/ppl/mix.exs", resolution: ResUnmatched, noteHas: "not a test or source file"},
		{name: "unmatched with suggestion in the same service", input: "plumber/ppl/test/action_test.exs", resolution: ResUnmatched, suggestions: []string{"plumber/ppl/test/actions_test.exs"}},
		{name: "unmatched, typo in the suffix", input: "plumber/ppl/test/actions_tst.exs", resolution: ResUnmatched, suggestions: []string{"plumber/ppl/test/actions_test.exs"}},
		{name: "unmatched, no cross-service noise", input: "plumber/ppl/test/user_tst.exs", resolution: ResUnmatched, suggestions: nil},
		{name: "unmatched, same file name elsewhere", input: "plumber/ppl/test/user_test.exs", resolution: ResUnmatched, suggestions: []string{"front/test/front/models/user_test.exs"}},
		{name: "not in commit", input: "plumber/ppl/test/new_test.exs", inWorkTree: []string{"plumber/ppl/test/new_test.exs"}, resolution: ResNotInCommit, noteHas: "not in commit 3f2a1c9"},
		{name: "service-relative not in commit", input: "test/new_test.exs", inWorkTree: []string{"front/test/new_test.exs"}, resolution: ResNotInCommit, noteHas: "front/test/new_test.exs"},
		{name: "rejected: semicolon", input: "front/test/foo_test.exs;rm", resolution: ResRejected, noteHas: `";"`},
		{name: "rejected: command substitution", input: "$(whoami)_test.exs", resolution: ResRejected, noteHas: `"$"`},
		{name: "rejected: backtick", input: "front/`id`_test.exs", resolution: ResRejected},
		{name: "rejected: pipe", input: "a|b_test.exs", resolution: ResRejected},
		{name: "rejected: ampersand", input: "a&b_test.exs", resolution: ResRejected},
		{name: "rejected: quote inside", input: `front/te"st.exs`, resolution: ResRejected},
		{name: "rejected: backslash", input: `front\test\foo_test.exs`, resolution: ResRejected},
		{name: "rejected: newline", input: "front/test/foo_test.exs\nrm", resolution: ResRejected, noteHas: "control character"},
		{name: "test name", input: "creates a pipeline", resolution: ResUnsupported, noteHas: "test name"},
		{name: "bare word", input: "createspipeline", resolution: ResUnsupported, noteHas: "test name"},
		{name: "target id", input: "ppl", resolution: ResMatched, target: "ppl", noteHas: "whole Ppl: QA / Test job"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSampleResolver(t, tc.cwd, tc.inWorkTree...)
			got := r.Resolve([]string{tc.input})[0]
			if got.Input != tc.input {
				t.Errorf("input = %q, want %q", got.Input, tc.input)
			}
			if got.Resolution != tc.resolution {
				t.Fatalf("resolution = %q, want %q (note: %s)", got.Resolution, tc.resolution, got.Note)
			}
			if tc.target != "" && got.Target != tc.target {
				t.Errorf("target = %q, want %q", got.Target, tc.target)
			}
			if tc.resolved != nil && !reflect.DeepEqual(got.Resolved, tc.resolved) {
				t.Errorf("resolved = %q, want %q", got.Resolved, tc.resolved)
			}
			if got.Resolved == nil {
				t.Errorf("resolved must never be null in JSON")
			}
			if tc.noteHas != "" && !strings.Contains(got.Note, tc.noteHas) {
				t.Errorf("note = %q, want it to contain %q", got.Note, tc.noteHas)
			}
			if tc.suggestions != nil || tc.resolution == ResAmbiguous {
				if !reflect.DeepEqual(got.Suggestions, tc.suggestions) {
					t.Errorf("suggestions = %q, want %q", got.Suggestions, tc.suggestions)
				}
			} else if tc.name == "unmatched, no cross-service noise" && len(got.Suggestions) > 0 {
				t.Errorf("suggestions = %q, want none from other services", got.Suggestions)
			}
			if (got.Resolution == ResRejected || got.Resolution == ResUnsupported || got.Resolution == ResAmbiguous || got.Resolution == ResUnmatched || got.Resolution == ResNotInCommit) && len(r.Picks()) != 0 {
				t.Errorf("an input that doesn't resolve must not select anything: %+v", r.Picks())
			}
		})
	}
}

func TestResolveNoCrossServiceSuggestions(t *testing.T) {
	r := newSampleResolver(t, "")
	got := r.Resolve([]string{"plumber/ppl/test/user_tst.exs"})[0]
	for _, s := range got.Suggestions {
		if !strings.HasPrefix(s, "plumber/ppl/") {
			t.Errorf("suggestion %q is from another service", s)
		}
	}
}

func TestPicksMergeAndDedupe(t *testing.T) {
	r := newSampleResolver(t, "")
	r.Resolve([]string{
		"plumber/ppl/test/actions_test.exs",
		"test/actions_test.exs",                 // same file, service-relative
		"plumber/ppl/test/actions_test.exs:12",  // line of a file already selected in full
		"front/test/foo_test.exs:3",             // only a line
		"front/test/front/models/user_test.exs", // front file
		"front/lib/front/models/user.ex",        // source: front runs whole job
		"plumber/ppl/test/ppls/model/ppls_queries_test.exs",
	})
	picks := r.Picks()
	if len(picks) != 2 {
		t.Fatalf("picks = %+v, want ppl and front", picks)
	}
	ppl, front := picks[0], picks[1]
	if ppl.Target.ID != "ppl" || front.Target.ID != "front" {
		t.Fatalf("picks must be in config order, got %s, %s", ppl.Target.ID, front.Target.ID)
	}
	if ppl.Whole {
		t.Errorf("ppl should run selected tests")
	}
	want := []string{"test/actions_test.exs", "test/ppls/model/ppls_queries_test.exs"}
	if !reflect.DeepEqual(ppl.Tests, want) {
		t.Errorf("ppl tests = %q, want %q (duplicates and covered lines removed)", ppl.Tests, want)
	}
	if !front.Whole || len(front.Tests) != 0 {
		t.Errorf("front got a source file, so the whole job must win: %+v", front)
	}
}

func TestSeparatorProblemRejectsSpaces(t *testing.T) {
	files := append([]string{}, sampleFiles...)
	files = append(files, "front/test/odd name_test.exs")
	r := newSampleResolver(t, "")
	r.Tree = NewTree(files)
	got := r.Resolve([]string{"front/test/odd name_test.exs"})
	// NormalizeInputs would split it; Resolve alone sees a test-name shape.
	if got[0].Resolution != ResUnsupported {
		t.Fatalf("got %+v", got[0])
	}
	got = r.Resolve([]string{"front/test/odd*_test.exs"})
	if got[0].Runs() && len(got[0].Resolved) > 0 {
		t.Errorf("an entry with a space can't go into a space-separated list: %+v", got[0])
	}
}

func TestNormalizeInputs(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"a/x_test.exs b/y_test.exs"}, []string{"a/x_test.exs", "b/y_test.exs"}},
		{[]string{"a/x_test.exs,b/y_test.exs"}, []string{"a/x_test.exs", "b/y_test.exs"}},
		{[]string{"  a/x_test.exs\n\tb/y_test.exs  "}, []string{"a/x_test.exs", "b/y_test.exs"}},
		{[]string{"creates a pipeline"}, []string{"creates a pipeline"}},
		{[]string{"'a/x_test.exs'", `"b/y_test.exs"`}, []string{"a/x_test.exs", "b/y_test.exs"}},
		{[]string{"a/x_test.exs", "a/x_test.exs", ""}, []string{"a/x_test.exs"}},
		{[]string{"'a/x_test.exs b/y_test.exs'"}, []string{"a/x_test.exs", "b/y_test.exs"}},
	}
	for _, tc := range cases {
		if got := NormalizeInputs(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("NormalizeInputs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveChanged(t *testing.T) {
	r := newSampleResolver(t, "")
	mapped, unmapped := r.ResolveChanged([]ChangedFile{
		{Path: "plumber/ppl/test/actions_test.exs"},
		{Path: "front/lib/front/models/user.ex"},
		{Path: "plumber/ppl/test/foo_test.exs", Deleted: true},
		{Path: "guard/lib/guard.ex", Deleted: true},
		{Path: "docs/README.md"},
	})
	if len(mapped) != 3 {
		t.Fatalf("mapped = %+v", mapped)
	}
	if mapped[0].Resolution != ResMatched || mapped[1].Resolution != ResMappedFromSource || mapped[2].Target != "guard" {
		t.Errorf("mapped = %+v", mapped)
	}
	if !reflect.DeepEqual(unmapped, []string{"plumber/ppl/test/foo_test.exs", "docs/README.md"}) {
		t.Errorf("unmapped = %q", unmapped)
	}
	picks := r.Picks()
	if len(picks) != 3 || picks[0].Whole || !picks[1].Whole || !picks[2].Whole {
		t.Errorf("picks = %+v", picks)
	}
}

func TestTreeQueries(t *testing.T) {
	tr := NewTree(sampleFiles)
	if !tr.HasDir("plumber/ppl/test") || !tr.HasDir("plumber") || tr.HasDir("plumber/ppl/test/actions_test.exs") {
		t.Error("dirs are derived from file paths")
	}
	if got := tr.FilesUnder("guard/test"); !reflect.DeepEqual(got, []string{"guard/test/api/org_test.exs", "guard/test/guard_test.exs"}) {
		t.Errorf("FilesUnder = %q", got)
	}
	if got := tr.FilesUnder("guard/tes"); len(got) != 0 {
		t.Errorf("FilesUnder must match whole segments, got %q", got)
	}
}
