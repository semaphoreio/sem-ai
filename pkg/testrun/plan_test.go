package testrun

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestPipelineAncestors(t *testing.T) {
	p := loadSamplePipeline(t)
	if got := p.Ancestors("Ppl: QA"); !reflect.DeepEqual(got, []string{"Ppl: Provision Test Image"}) {
		t.Errorf("Ancestors(Ppl: QA) = %q", got)
	}
	if got := p.Ancestors("Ppl: Deployment Preconditions"); !reflect.DeepEqual(got, []string{"Ppl: Provision Prod Image"}) {
		t.Errorf("got %q", got)
	}

	seq, err := ParsePipeline([]byte("blocks:\n  - name: A\n    task: {jobs: [{name: a}]}\n  - name: B\n    task: {jobs: [{name: b}]}\n  - name: C\n    task: {jobs: [{name: c}]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := seq.Ancestors("C"); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Errorf("without dependencies every earlier block is an ancestor, got %q", got)
	}

	chain, _ := ParsePipeline([]byte("blocks:\n  - {name: A, dependencies: [], task: {jobs: [{name: a}]}}\n  - {name: B, dependencies: [A], task: {jobs: [{name: b}]}}\n  - {name: C, dependencies: [B], task: {jobs: [{name: c}]}}\n  - {name: D, dependencies: [], task: {jobs: [{name: d}]}}\n"))
	if got := chain.Ancestors("C"); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Errorf("transitive ancestors = %q", got)
	}
}

func TestPipelineCheckTarget(t *testing.T) {
	p := loadSamplePipeline(t)
	cfg := loadSampleConfig(t)
	for _, tg := range cfg.Targets {
		if msg := p.CheckTarget(tg); msg != "" {
			t.Errorf("sample target %s: %s", tg.ID, msg)
		}
	}
	cases := []struct {
		target Target
		want   string
	}{
		{Target{ID: "x", Block: "Ppl: Q A", Job: "Test"}, `block "Ppl: Q A" is not in the pipeline (closest: "Ppl: QA"`},
		{Target{ID: "x", Block: "Ppl: QA", Job: "Tests"}, `job "Tests" is not in block "Ppl: QA" (closest: "Test"`},
		{Target{ID: "x", Block: "Ppl: QA", Job: "Test", WithJobs: []string{"Lint"}}, `with_jobs entry "Lint" is not in block "Ppl: QA"`},
	}
	for _, tc := range cases {
		if got := p.CheckTarget(&tc.target); !strings.Contains(got, tc.want) {
			t.Errorf("CheckTarget(%+v) = %q, want it to contain %q", tc.target, got, tc.want)
		}
	}
	matrix, _ := ParsePipeline([]byte("blocks:\n  - name: A\n    task:\n      jobs:\n        - name: T\n          matrix: [{env_var: X, values: [a, b]}]\n"))
	one := 1
	if got := matrix.CheckTarget(&Target{ID: "m", Block: "A", Job: "T", Parallelism: &one}); !strings.Contains(got, "matrix") {
		t.Errorf("parallelism on a matrix job must be flagged, got %q", got)
	}
}

func TestPipelineMatchInclude(t *testing.T) {
	p := loadSamplePipeline(t)
	if got := p.MatchInclude(IncludeRule{Block: "*: QA", Job: "Credo"}); !reflect.DeepEqual(got, []string{"Ppl: QA / Credo"}) {
		t.Errorf("got %q", got)
	}
	if got := p.MatchInclude(IncludeRule{Block: "*: QA", Job: "Lint"}); !reflect.DeepEqual(got, []string{"Guard: QA / Lint", "Docs: QA / Lint"}) {
		t.Errorf("got %q", got)
	}
	if got := p.MatchInclude(IncludeRule{Block: "Docs: QA"}); !reflect.DeepEqual(got, []string{"Docs: QA"}) {
		t.Errorf("a rule without job keeps the whole block, got %q", got)
	}
	if got := p.MatchInclude(IncludeRule{Block: "*: QA", Job: "Nope"}); len(got) != 0 {
		t.Errorf("got %q", got)
	}
}

// TestSelectionMatchesAppendixA builds the contract's Appendix A example and
// compares the bytes.
func TestSelectionMatchesAppendixA(t *testing.T) {
	cfg := loadSampleConfig(t)
	p := loadSamplePipeline(t)
	plan, err := BuildPlan(cfg, p, []Pick{{Target: cfg.TargetByID("ppl"), Tests: []string{"test/ppl/foo_test.exs"}}}, []IncludeRule{{Block: "*: QA", Job: "Lint"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"v":1,"targets":[{"block":"Ppl: QA","job":"Test","mode":"selected","tests":["test/ppl/foo_test.exs"],"env":"TEST_FILE","with_jobs":["Credo"]}],"include":[{"block":"*: QA","job":"Lint"}]}`
	if string(plan.Encoded) != want {
		t.Errorf("selection =\n%s\nwant (Appendix A example)\n%s", plan.Encoded, want)
	}
	if len(plan.Targets) != 1 || plan.Targets[0].Mode != ModeSelected || !reflect.DeepEqual(plan.Targets[0].SetupBlocks, []string{"Ppl: Provision Test Image"}) {
		t.Errorf("plan = %+v", plan.Targets)
	}
}

func TestSelectionFields(t *testing.T) {
	cfg := loadSampleConfig(t)
	cfg.PipelineFile = ".semaphore/selective-only.yml"
	p := loadSamplePipeline(t)
	plan, err := BuildPlan(cfg, p, []Pick{
		{Target: cfg.TargetByID("ppl"), Whole: true, Note: "whole job: a source file was given"},
		{Target: cfg.TargetByID("guard"), Tests: []string{"test/guard_test.exs", "test/api/org_test.exs"}},
	}, []IncludeRule{{Block: "*: QA", Job: "Nope"}, {Block: "Docs: QA"}})
	if err != nil {
		t.Fatal(err)
	}
	var sel map[string]any
	if err := json.Unmarshal(plan.Encoded, &sel); err != nil {
		t.Fatal(err)
	}
	if sel["pipeline_file"] != "selective-only.yml" {
		t.Errorf("pipeline_file must be the base name, got %v", sel["pipeline_file"])
	}
	targets := sel["targets"].([]any)
	whole := targets[0].(map[string]any)
	if whole["mode"] != ModeWholeJob || whole["tests"] != nil || whole["env"] != nil || whole["format"] != nil {
		t.Errorf("whole_job target carries only block/job/mode/with_jobs/parallelism: %v", whole)
	}
	if !reflect.DeepEqual(whole["with_jobs"], []any{"Credo"}) {
		t.Errorf("with_jobs kept for whole jobs: %v", whole)
	}
	guard := targets[1].(map[string]any)
	if guard["format"] != "newline" || guard["parallelism"] != float64(1) || guard["env"] != "GUARD_TESTS" {
		t.Errorf("guard = %v", guard)
	}
	if !reflect.DeepEqual(sel["include"], []any{map[string]any{"block": "Docs: QA"}}) {
		t.Errorf("an include rule matching nothing must be dropped: %v", sel["include"])
	}
	if !strings.Contains(strings.Join(plan.Warnings, "\n"), `"*: QA/Nope" matches no job`) {
		t.Errorf("warnings = %q", plan.Warnings)
	}
	if plan.Targets[0].Note == "" || plan.Targets[0].Tests == nil {
		t.Errorf("whole-job plan target keeps its note and an empty tests list: %+v", plan.Targets[0])
	}
}

func manyTests(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s/some/deeply/nested/dir/file_%04d_test.exs", prefix, i)
	}
	return out
}

func TestCoarsenLargestTargetFirst(t *testing.T) {
	cfg := loadSampleConfig(t)
	p := loadSamplePipeline(t)
	big := manyTests("test/ppl", 900) // ~45 KB alone
	small := manyTests("test/front", 50)
	plan, err := BuildPlan(cfg, p, []Pick{
		{Target: cfg.TargetByID("ppl"), Tests: big},
		{Target: cfg.TargetByID("front"), Tests: small},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Encoded) > MaxSelectionBytes {
		t.Fatalf("selection is %d bytes, over budget", len(plan.Encoded))
	}
	if plan.Targets[0].Mode != ModeWholeJob || plan.Targets[0].Note != "coarsened: list over budget" || len(plan.Targets[0].Tests) != 0 {
		t.Errorf("the largest target must be coarsened: %+v", plan.Targets[0])
	}
	if plan.Targets[1].Mode != ModeSelected || len(plan.Targets[1].Tests) != 50 {
		t.Errorf("the small target keeps its list: mode %s, %d tests", plan.Targets[1].Mode, len(plan.Targets[1].Tests))
	}
	if !strings.Contains(strings.Join(plan.Warnings, "\n"), "coarsened: list over budget: target ppl runs its whole job (900 selected entries") {
		t.Errorf("warnings = %q", plan.Warnings)
	}
	var sel SelectionV1
	_ = json.Unmarshal(plan.Encoded, &sel)
	if sel.Targets[0].Mode != ModeWholeJob || sel.Targets[0].Tests != nil || sel.Targets[0].Env != "" {
		t.Errorf("coarsened target on the wire = %+v", sel.Targets[0])
	}
}

func TestCoarsenSeveralTargets(t *testing.T) {
	cfg := loadSampleConfig(t)
	p := loadSamplePipeline(t)
	plan, err := BuildPlan(cfg, p, []Pick{
		{Target: cfg.TargetByID("ppl"), Tests: manyTests("test/ppl", 700)},
		{Target: cfg.TargetByID("front"), Tests: manyTests("test/front", 800)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Targets[0].Mode != ModeWholeJob || plan.Targets[1].Mode != ModeWholeJob {
		t.Errorf("both lists are over budget together: %s, %s", plan.Targets[0].Mode, plan.Targets[1].Mode)
	}
	// front is larger, so it goes first.
	if !strings.Contains(plan.Warnings[0], "target front") {
		t.Errorf("largest first: %q", plan.Warnings)
	}
}

func TestSelectionTooLarge(t *testing.T) {
	cfg := loadSampleConfig(t)
	p := loadSamplePipeline(t)
	var rules []IncludeRule
	for i := 1; i < 300; i++ {
		rules = append(rules, IncludeRule{Block: strings.Repeat("*", i)})
	}
	_, err := BuildPlan(cfg, p, nil, rules)
	if err == nil || err.Code != CodeSelectionTooLarge {
		t.Fatalf("err = %v", err)
	}
}

func TestExpandProfiles(t *testing.T) {
	cfg := loadSampleConfig(t)
	rules, warnings := ExpandProfiles(cfg, []string{"lint", "lnt", "lint"})
	if len(rules) != 2 {
		t.Errorf("rules = %+v (duplicates removed)", rules)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `did you mean "lint"`) {
		t.Errorf("warnings = %q", warnings)
	}
}

func TestPlanFromSelection(t *testing.T) {
	cfg := loadSampleConfig(t)
	pts, err := PlanFromSelection(`{"v":1,"targets":[{"block":"Ppl: QA","job":"Test","mode":"selected","tests":["test/a_test.exs"],"env":"TEST_FILE"},{"block":"X","job":"Y","mode":"whole_job"}]}`, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pts[0].Target != "ppl" || !reflect.DeepEqual(pts[0].Tests, []string{"test/a_test.exs"}) || pts[1].Target != "X / Y" || pts[1].Tests == nil {
		t.Errorf("plan = %+v", pts)
	}
	if got := testsFromPlan(pts, cfg); !reflect.DeepEqual(got, []string{"plumber/ppl/test/a_test.exs"}) {
		t.Errorf("rerun inputs = %q", got)
	}
}

func TestIdempotencyKey(t *testing.T) {
	a := IdempotencyKey("p", "sha1", []byte(`{"v":1}`))
	if a != IdempotencyKey("p", "sha1", []byte(`{"v":1}`)) {
		t.Error("key must be stable")
	}
	for _, other := range []string{IdempotencyKey("q", "sha1", []byte(`{"v":1}`)), IdempotencyKey("p", "sha2", []byte(`{"v":1}`)), IdempotencyKey("p", "sha1", []byte(`{"v":1,"include":[]}`))} {
		if other == a {
			t.Error("key must change with project, commit and selection")
		}
	}
}

func TestUncommittedUnder(t *testing.T) {
	cfg := loadSampleConfig(t)
	under, other := UncommittedUnder([]string{"plumber/ppl/lib/ppl/x.ex", "front/lib/y.ex", "README.md"}, []*Target{cfg.TargetByID("ppl")})
	if !reflect.DeepEqual(under, []string{"plumber/ppl/lib/ppl/x.ex"}) || len(other) != 2 {
		t.Errorf("under = %q, other = %q", under, other)
	}
}
