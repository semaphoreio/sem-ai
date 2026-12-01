package testrun

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseSampleConfig(t *testing.T) {
	cfg := loadSampleConfig(t)
	if cfg.PipelineFile != ".semaphore/semaphore.yml" || len(cfg.Targets) != 3 || len(cfg.Profiles) != 2 {
		t.Fatalf("cfg = %+v", cfg)
	}
	ppl := cfg.TargetByID("ppl")
	if ppl.StripPrefix != "plumber/ppl/" || ppl.Env != "TEST_FILE" || !ppl.SupportsLine || !ppl.AcceptsDirs || !reflect.DeepEqual(ppl.WithJobs, []string{"Credo"}) {
		t.Errorf("ppl = %+v", ppl)
	}
	guard := cfg.TargetByID("guard")
	if guard.StripPrefix != "guard/" {
		t.Errorf("strip_prefix must be normalized to end in /, got %q", guard.StripPrefix)
	}
	if guard.Format != FormatNewline || guard.Parallelism == nil || *guard.Parallelism != 1 {
		t.Errorf("guard = %+v", guard)
	}
	if cfg.TargetByID("front").Format != FormatSpace {
		t.Error("format defaults to space")
	}
	lint := cfg.ProfileByName("lint")
	want := []IncludeRule{{Block: "*: QA", Job: "Credo"}, {Block: "*: QA", Job: "Lint"}}
	if !reflect.DeepEqual(lint.Rules, want) {
		t.Errorf("lint rules = %+v", lint.Rules)
	}
	checks := cfg.ProfileByName("checks")
	if !reflect.DeepEqual(checks.Rules, []IncludeRule{{Block: "*: Deployment Preconditions", Job: "Check code"}}) {
		t.Errorf("checks rules = %+v", checks.Rules)
	}
}

func TestParseProfileEntry(t *testing.T) {
	cases := map[string]IncludeRule{
		"*: QA/Credo":                  {Block: "*: QA", Job: "Credo"},
		"Ppl: QA / Test":               {Block: "Ppl: QA", Job: "Test"},
		"Build a/b / Job":              {Block: "Build a/b", Job: "Job"},
		"Docs: QA":                     {Block: "Docs: QA"},
		"*: Deployment Preconditions/": {Block: "*: Deployment Preconditions"},
	}
	for in, want := range cases {
		if got := ParseProfileEntry(in); got != want {
			t.Errorf("ParseProfileEntry(%q) = %+v, want %+v", in, got, want)
		}
	}
}

func TestParseConfigProfileMappingForm(t *testing.T) {
	cfg, err := ParseConfig([]byte(`version: v1
targets:
  - {id: a, block: A, job: T, match: ["a/**"], env: X}
profiles:
  odd:
    - {block: "Build a/b", job: "Lint"}
`), ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ProfileByName("odd").Rules; !reflect.DeepEqual(got, []IncludeRule{{Block: "Build a/b", Job: "Lint"}}) {
		t.Errorf("rules = %+v", got)
	}
}

func TestParseConfigInvalid(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		line    int
		problem string
	}{
		{"yaml syntax", "version: v1\ntargets: [\n", 2, "did not find"},
		{"unknown version", "version: v2\ntargets: []\nprofiles: {a: [\"x/y\"]}\n", 1, "version \"v2\" is not supported"},
		{"no targets", "version: v1\n", 1, "no targets defined"},
		{"missing env", "version: v1\ntargets:\n  - id: a\n    block: A\n    job: T\n    match: [\"a/**\"]\n", 3, "has no env"},
		{"bad env", "version: v1\ntargets:\n  - id: a\n    block: A\n    job: T\n    match: [\"a/**\"]\n    env: 1BAD\n", 7, "not a valid environment variable name"},
		{"bad format", "version: v1\ntargets:\n  - id: a\n    block: A\n    job: T\n    match: [\"a/**\"]\n    env: X\n    format: tabs\n", 8, "format \"tabs\""},
		{"duplicate id", "version: v1\ntargets:\n  - {id: a, block: A, job: T, match: [\"a/**\"], env: X}\n  - {id: a, block: B, job: T, match: [\"b/**\"], env: X}\n", 4, "already used at line 3"},
		{"same job twice", "version: v1\ntargets:\n  - {id: a, block: A, job: T, match: [\"a/**\"], env: X}\n  - {id: b, block: A, job: T, match: [\"b/**\"], env: X}\n", 4, "both select A / T"},
		{"no match", "version: v1\ntargets:\n  - {id: a, block: A, job: T, env: X}\n", 3, "no match patterns"},
		{"bad glob", "version: v1\ntargets:\n  - id: a\n    block: A\n    job: T\n    match: [\"a/[x\"]\n    env: X\n", 6, "not a valid glob"},
		{"bad parallelism", "version: v1\ntargets:\n  - {id: a, block: A, job: T, match: [\"a/**\"], env: X, parallelism: 0}\n", 3, "parallelism"},
		{"bad bool", "version: v1\ntargets:\n  - {id: a, block: A, job: T, match: [\"a/**\"], env: X, supports_line: maybe}\n", 3, "expected true or false"},
		{"bad id", "version: v1\ntargets:\n  - {id: \"a b\", block: A, job: T, match: [\"a/**\"], env: X}\n", 3, "must be letters"},
		{"empty profile", "version: v1\ntargets:\n  - {id: a, block: A, job: T, match: [\"a/**\"], env: X}\nprofiles:\n  lint: []\n", 5, "lists no jobs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.yaml), ConfigPath)
			if err == nil {
				t.Fatal("expected CONFIG_INVALID")
			}
			if err.Code != CodeConfigInvalid || err.Retry != RetryAfterFix || err.ExitCode() != ExitBadCall {
				t.Errorf("err = %+v", err)
			}
			probs := err.Details["problems"].([]configProblem)
			if probs[0].Line != tc.line || !strings.Contains(probs[0].Problem, tc.problem) {
				t.Errorf("first problem = %+v, want line %d containing %q", probs[0], tc.line, tc.problem)
			}
			if !strings.Contains(err.Fix, ConfigPath) || (tc.line > 0 && !strings.Contains(err.Fix, "line")) {
				t.Errorf("fix must name the file and line: %q", err.Fix)
			}
		})
	}
}

func TestParseConfigWarnsOnUnknownKeys(t *testing.T) {
	cfg, err := ParseConfig([]byte(`targets:
  - {id: a, block: A, job: T, match: ["a/**"], env: X, retries: 3}
owner: team-x
`), ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cfg.Warnings, "\n")
	for _, want := range []string{"no version given", `unknown key "retries"`, `unknown key "owner"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings %q missing %q", cfg.Warnings, want)
		}
	}
}

func TestTargetOwns(t *testing.T) {
	cfg := loadSampleConfig(t)
	ppl := cfg.TargetByID("ppl")
	for p, want := range map[string]bool{
		"plumber/ppl/test/actions_test.exs": true,
		"plumber/ppl/test/new_test.exs":     true,
		"plumber/ppl/lib/ppl/x.ex":          true,
		"plumber/ppl/mix.exs":               false, // has sources, so only tests and sources count
		"front/lib/x.ex":                    false,
	} {
		if got := ppl.Owns(p); got != want {
			t.Errorf("ppl.Owns(%q) = %v, want %v", p, got, want)
		}
	}
	noSources := &Target{Match: []string{"svc/test/**"}, StripPrefix: "svc/"}
	if !noSources.Owns("svc/mix.exs") {
		t.Error("without sources, everything under strip_prefix counts")
	}
}
