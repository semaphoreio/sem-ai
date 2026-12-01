package testrun

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/testparse"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func samplePlan() []PlanTarget {
	return []PlanTarget{
		{Target: "ppl", Block: "Ppl: QA", Job: "Test", Mode: ModeSelected, Tests: []string{"test/a_test.exs", "test/b_test.exs"}, SetupBlocks: []string{"Ppl: Provision Test Image"}},
		{Target: "front", Block: "Front: QA", Job: "Elixir Tests", Mode: ModeWholeJob, Tests: []string{}, SetupBlocks: []string{"Front: Provision Test Image"}},
	}
}

func report(total, passed, failed, skipped int, tests ...testparse.TestResult) *testparse.TestReport {
	return &testparse.TestReport{Total: total, Passed: passed, Failed: failed, Skipped: skipped, Tests: tests}
}

func job(block, name, result string, rep *testparse.TestReport) JobSnapshot {
	return JobSnapshot{Block: block, Name: name, ID: strings.ReplaceAll(strings.ToLower(block+"-"+name), " ", ""), Status: "finished", Result: result, Report: rep}
}

func doneSnap(result, reason string, jobs ...JobSnapshot) *Snapshot {
	return &Snapshot{
		WorkflowID: "wf-1", PipelineID: "ppl-1", State: "done", Result: result, ResultReason: reason,
		CreatedAt: t0, RunningAt: t0.Add(20 * time.Second), DoneAt: t0.Add(130 * time.Second),
		Jobs: jobs,
	}
}

func setupJobs() []JobSnapshot {
	return []JobSnapshot{
		job("Ppl: Provision Test Image", "Build test image", "passed", nil),
		job("Front: Provision Test Image", "Build test image", "passed", nil),
	}
}

func jobURL(id string) string {
	if id == "" {
		return ""
	}
	return "https://org.semaphoreci.com/jobs/" + id
}

func failedTest(name, file, details string) testparse.TestResult {
	return testparse.TestResult{Name: name, Package: "Ppl.FooTest", Status: "failed", File: file, Message: "Assertion with == failed", Details: details}
}

func intp(i int) *int { return &i }

func TestClassify(t *testing.T) {
	front := job("Front: QA", "Elixir Tests", "passed", report(10, 10, 0, 0))
	pplPassed := job("Ppl: QA", "Test", "passed", report(4, 4, 0, 0))
	pplFailed := job("Ppl: QA", "Test", "failed", report(4, 3, 1, 0,
		failedTest("test creates a pipeline", "test/ppl/foo_test.exs", "Assertion with == failed\ncode: assert x == y\nleft: \"failed\"\nright: \"done\"\nstacktrace:\n  test/ppl/foo_test.exs:42: (test)")))
	pplFailed.Failure = &JobFailure{Command: "make test.ex", ExitCode: intp(2), Excerpt: "1 failure"}
	credoFailed := job("Ppl: QA", "Credo", "failed", nil)
	credoFailed.Failure = &JobFailure{Command: "make lint.ex", ExitCode: intp(1), Excerpt: "lib/x.ex:3: warning"}
	neverStarted := job("Front: QA", "Elixir Tests", "failed", nil)
	neverStarted.Failure = &JobFailure{PlatformReason: "Job did not start: machine quota reached"}

	cases := []struct {
		name    string
		snap    *Snapshot
		plan    []PlanTarget
		status  string
		outcome string
		exit    int
		warnHas string
		check   func(t *testing.T, c Classification)
	}{
		{name: "initializing is queued", snap: &Snapshot{State: "initializing", CreatedAt: t0}, status: StatusQueued, exit: ExitStillRunning},
		{name: "running", snap: &Snapshot{State: "running", CreatedAt: t0, RunningAt: t0.Add(5 * time.Second)}, status: StatusRunning, exit: ExitStillRunning,
			check: func(t *testing.T, c Classification) {
				if c.Timing.ElapsedS != 100 || c.Timing.QueuedS == nil || *c.Timing.QueuedS != 5 {
					t.Errorf("timing = %+v", c.Timing)
				}
			}},
		{name: "passed", snap: doneSnap("passed", "", append(setupJobs(), pplPassed, front)...), status: StatusDone, outcome: OutcomePassed, exit: ExitPassed,
			check: func(t *testing.T, c Classification) {
				if c.Counts.SelectedFiles != 2 || c.Counts.ExecutedTests != 14 || c.Counts.Passed != 14 {
					t.Errorf("counts = %+v", c.Counts)
				}
				if c.Timing.ElapsedS != 130 || *c.Timing.QueuedS != 20 {
					t.Errorf("timing = %+v", c.Timing)
				}
			}},
		{name: "passed with parallel copies", snap: doneSnap("passed", "", job("Ppl: QA", "Test - 1/2", "passed", report(2, 2, 0, 0)), job("Ppl: QA", "Test - 2/2", "passed", report(0, 0, 0, 0)), front), status: StatusDone, outcome: OutcomePassed, exit: ExitPassed},
		{name: "tests failed", snap: doneSnap("failed", "test", append(setupJobs(), pplFailed, front)...), status: StatusDone, outcome: OutcomeTestsFailed, exit: ExitCodeFailed,
			check: func(t *testing.T, c Classification) {
				f := c.Failures[0]
				if f.Test != `Ppl.FooTest "test creates a pipeline"` || f.File != "test/ppl/foo_test.exs" || f.Line != 42 || f.Target != "ppl" || f.JobURL != "https://org.semaphoreci.com/jobs/ppl:qa-test" {
					t.Errorf("failure = %+v", f)
				}
				if f.Message != "Assertion with == failed" || !strings.Contains(f.Excerpt, `right: "done"`) {
					t.Errorf("message/excerpt = %q / %q", f.Message, f.Excerpt)
				}
				if len(c.FailedJobs) != 1 || c.FailedJobs[0].FailedCommand != "make test.ex" {
					t.Errorf("failed jobs are listed too: %+v", c.FailedJobs)
				}
			}},
		{name: "tests_failed beats job_failed", snap: doneSnap("failed", "test", pplFailed, credoFailed, front), status: StatusDone, outcome: OutcomeTestsFailed, exit: ExitCodeFailed,
			check: func(t *testing.T, c Classification) {
				if len(c.FailedJobs) != 2 {
					t.Errorf("all failed jobs are listed: %+v", c.FailedJobs)
				}
			}},
		{name: "job failed without test failures", snap: doneSnap("failed", "test", pplPassed, credoFailed, front), status: StatusDone, outcome: OutcomeJobFailed, exit: ExitCodeFailed,
			check: func(t *testing.T, c Classification) {
				fj := c.FailedJobs[0]
				if fj.Block != "Ppl: QA" || fj.Job != "Credo" || fj.FailedCommand != "make lint.ex" || *fj.ExitCode != 1 || fj.Excerpt != "lib/x.ex:3: warning" {
					t.Errorf("failed job = %+v", fj)
				}
			}},
		{name: "job_failed beats platform", snap: doneSnap("failed", "test", credoFailed, neverStarted, pplPassed), status: StatusDone, outcome: OutcomeJobFailed, exit: ExitCodeFailed},
		{name: "selected target ran 0 tests", snap: doneSnap("passed", "", job("Ppl: QA", "Test", "passed", report(0, 0, 0, 0)), front), status: StatusDone, outcome: OutcomeNoTestsRan, exit: ExitCodeFailed, warnHas: "ppl ran 0 tests"},
		{name: "selected tests all skipped", snap: doneSnap("passed", "", job("Ppl: QA", "Test", "passed", report(2, 0, 0, 2)), front), status: StatusDone, outcome: OutcomeNoTestsRan, exit: ExitCodeFailed},
		{name: "selected target job missing", snap: doneSnap("passed", "", front), status: StatusDone, outcome: OutcomeNoTestsRan, exit: ExitCodeFailed, warnHas: "did not run"},
		{name: "no report: passed but unverified", snap: doneSnap("passed", "", job("Ppl: QA", "Test", "passed", nil), front), status: StatusDone, outcome: OutcomePassed, exit: ExitPassed, warnHas: "unverified: ppl publishes no test report"},
		{name: "whole-job target needs no report", snap: doneSnap("passed", "", pplPassed, job("Front: QA", "Elixir Tests", "passed", nil)), status: StatusDone, outcome: OutcomePassed, exit: ExitPassed},
		{name: "stuck pipeline", snap: doneSnap("failed", "stuck", pplPassed), status: StatusDone, outcome: OutcomePlatformError, exit: ExitNotYourCode, warnHas: "failed (stuck)"},
		{name: "job never started", snap: doneSnap("failed", "test", pplPassed, neverStarted), status: StatusDone, outcome: OutcomePlatformError, exit: ExitNotYourCode,
			check: func(t *testing.T, c Classification) {
				if c.FailedJobs[0].PlatformReason == "" {
					t.Errorf("platform reason missing: %+v", c.FailedJobs)
				}
			}},
		{name: "stopped by a person", snap: doneSnap("stopped", "user", job("Ppl: QA", "Test", "stopped", nil)), status: StatusDone, outcome: OutcomeCanceled, exit: ExitNotYourCode, warnHas: "stopped by a person"},
		{name: "superseded", snap: doneSnap("canceled", "strategy"), status: StatusDone, outcome: OutcomeCanceled, exit: ExitNotYourCode, warnHas: "superseded"},
		{name: "test failure beats cancel", snap: doneSnap("stopped", "user", pplFailed), status: StatusDone, outcome: OutcomeTestsFailed, exit: ExitCodeFailed},
		{name: "malformed pipeline", snap: func() *Snapshot {
			s := doneSnap("failed", "malformed")
			s.ErrorDescription = "selection rejected: block \"Ppl: QA\" has no job \"Tests\""
			return s
		}(), status: StatusDone, outcome: OutcomeJobFailed, exit: ExitCodeFailed,
			check: func(t *testing.T, c Classification) {
				if c.FailedJobs[0].Block != "Pipeline initialization" || !strings.Contains(c.FailedJobs[0].Excerpt, "selection rejected") {
					t.Errorf("failed jobs = %+v", c.FailedJobs)
				}
			}},
		{name: "timeout", snap: doneSnap("stopped", "timeout", job("Ppl: QA", "Test", "stopped", nil)), status: StatusDone, outcome: OutcomeJobFailed, exit: ExitCodeFailed},
		{name: "failed with nothing to show is never green", snap: doneSnap("failed", "test", pplPassed, front), status: StatusDone, outcome: OutcomePlatformError, exit: ExitNotYourCode, warnHas: "no failed job or test"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := tc.plan
			if plan == nil {
				plan = samplePlan()
			}
			c := Classify(tc.snap, plan, t0.Add(100*time.Second), jobURL)
			if c.Status != tc.status || c.Outcome != tc.outcome {
				t.Fatalf("status/outcome = %s/%s, want %s/%s (warnings %q)", c.Status, c.Outcome, tc.status, tc.outcome, c.Warnings)
			}
			res := &RunResult{Status: c.Status, Outcome: c.Outcome}
			if got := ExitCode(res); got != tc.exit {
				t.Errorf("exit code = %d, want %d", got, tc.exit)
			}
			if tc.warnHas != "" && !strings.Contains(strings.Join(c.Warnings, "\n"), tc.warnHas) {
				t.Errorf("warnings %q, want one containing %q", c.Warnings, tc.warnHas)
			}
			if tc.check != nil {
				tc.check(t, c)
			}
		})
	}
}

func TestClassifyCapsFailures(t *testing.T) {
	var tests []testparse.TestResult
	for i := 0; i < 25; i++ {
		tests = append(tests, failedTest(fmt.Sprintf("test %d", i), "test/a_test.exs", strings.Repeat("line\n", 100)))
	}
	snap := doneSnap("failed", "test", job("Ppl: QA", "Test", "failed", report(25, 0, 25, 0, tests...)))
	c := Classify(snap, samplePlan(), t0, jobURL)
	if len(c.Failures) != maxFailures {
		t.Errorf("failures = %d, want %d", len(c.Failures), maxFailures)
	}
	if !strings.Contains(strings.Join(c.Warnings, "\n"), "5 more failed tests not shown") {
		t.Errorf("warnings = %q", c.Warnings)
	}
	if n := strings.Count(c.Failures[0].Excerpt, "\n") + 1; n > maxExcerptLines {
		t.Errorf("excerpt has %d lines", n)
	}
}

func TestNextSteps(t *testing.T) {
	n := NextContext{RunID: "wf-1", Tests: []string{"plumber/ppl/test/a_test.exs", "test/odd dir/x.exs"}, Include: []string{"lint"}, StatusWaitCLI: 100}
	cases := []struct {
		res     *RunResult
		cliHas  string
		mcpTool string
	}{
		{&RunResult{Status: StatusRunning}, "sem-ai test status wf-1 --wait 100", "test_status"},
		{&RunResult{Status: StatusDone, Outcome: OutcomeTestsFailed, Failures: []TestFailure{{JobURL: "https://x/jobs/j1"}}}, "sem-ai test run plumber/ppl/test/a_test.exs 'test/odd dir/x.exs' --include lint", "test_run"},
		{&RunResult{Status: StatusDone, Outcome: OutcomeJobFailed, FailedJobs: []FailedJob{{Block: "B", Job: "J", FailedCommand: "make lint", JobURL: "https://x/jobs/j9"}}}, "sem-ai job log j9", "job_log"},
		{&RunResult{Status: StatusDone, Outcome: OutcomeNoTestsRan}, "sem-ai test targets", "test_targets"},
		{&RunResult{Status: StatusDone, Outcome: OutcomePlatformError}, "--force-new", "test_run"},
		{&RunResult{Status: StatusDone, Outcome: OutcomeCanceled}, "--force-new", "test_run"},
		{&RunResult{DryRun: &DryRun{}}, "sem-ai test run plumber/ppl/test/a_test.exs", "test_run"},
	}
	for _, tc := range cases {
		steps := NextSteps(tc.res, n)
		if len(steps) == 0 {
			t.Fatalf("next must never be empty for %+v", tc.res)
		}
		if !strings.Contains(steps[0].CLI, tc.cliHas) {
			t.Errorf("%s/%s: next[0].cli = %q, want %q", tc.res.Status, tc.res.Outcome, steps[0].CLI, tc.cliHas)
		}
		if steps[0].MCP == nil || steps[0].MCP.Tool != tc.mcpTool {
			t.Errorf("%s/%s: next[0].mcp = %+v, want tool %s", tc.res.Status, tc.res.Outcome, steps[0].MCP, tc.mcpTool)
		}
	}
	passed := NextSteps(&RunResult{Status: StatusDone, Outcome: OutcomePassed}, n)
	if !strings.Contains(passed[0].Why, "ready for review") {
		t.Errorf("passed next = %+v", passed)
	}
	n.NewerRunID = "wf-2"
	canceled := NextSteps(&RunResult{Status: StatusDone, Outcome: OutcomeCanceled}, n)
	if canceled[0].CLI != "sem-ai test status wf-2 --wait 100" {
		t.Errorf("a superseded run points at the newer one: %+v", canceled[0])
	}
}

func TestRenderTextShape(t *testing.T) {
	res := &RunResult{
		ContractVersion: ContractVersion, RunID: "7b1c2e4f-aaaa", URL: "https://org.semaphoreci.com/workflows/7b1c2e4f-aaaa",
		Status: StatusDone, Outcome: OutcomeTestsFailed,
		Commit:   Commit{Project: "semaphore", Branch: "feature-x", SHA: "3f2a1c9deadbeef"},
		Plan:     samplePlan()[:1],
		Counts:   &Counts{ExecutedTests: 4, Failed: 1, Passed: 3},
		Failures: []TestFailure{{Test: `Ppl.FooTest "creates a pipeline"`, File: "test/ppl/foo_test.exs", Line: 42, Message: "Assertion with == failed", Excerpt: "Assertion with == failed\nleft:  \"failed\"\nright: \"done\""}},
		Inputs:   []InputResolution{{Input: "plumber/ppl/test/ppl/foo_test.exs", Resolution: ResMatched, Target: "ppl", Resolved: []string{"test/ppl/foo_test.exs"}}, {Input: "plumber/ppl/test/ppl/baz_test.exs", Resolution: ResNotInCommit, Resolved: []string{}, Note: "not in commit 3f2a1c9; commit and push it first"}},
		Timing:   Timing{ElapsedS: 130},
		Warnings: []string{},
	}
	res.Next = NextSteps(res, NextContext{RunID: res.RunID, Tests: []string{"plumber/ppl/test/ppl/foo_test.exs"}})
	var b bytes.Buffer
	RenderText(&b, res)
	out := b.String()
	if !strings.HasPrefix(out, "FAILED  1 of 4 tests failed · Ppl: QA / Test (2 selected entries) · 2m10s\n") {
		t.Errorf("first line: %q", strings.SplitN(out, "\n", 2)[0])
	}
	for _, want := range []string{"✗ Ppl.FooTest \"creates a pipeline\"   test/ppl/foo_test.exs:42", "right: \"done\"", "not in commit", "\nNext:\n", "sem-ai test run plumber/ppl/test/ppl/foo_test.exs"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out[strings.LastIndex(out, "\nNext:"):], "sem-ai test run") {
		t.Error("output must end with the Next section")
	}

	var e bytes.Buffer
	RenderErrorText(&e, &Error{Code: CodeHeadNotPushed, Message: "Commit 3f2a1c9 is not on origin/feature-x.", Fix: "git push origin feature-x", Retry: RetryAfterFix})
	if !strings.HasPrefix(e.String(), "ERROR  HEAD_NOT_PUSHED: ") || !strings.Contains(e.String(), "\nNext:\n") {
		t.Errorf("error text:\n%s", e.String())
	}
}

func TestCompactKeepsCounts(t *testing.T) {
	res := &RunResult{Status: StatusDone, Outcome: OutcomeTestsFailed, Counts: &Counts{ExecutedTests: 500, Failed: 40}}
	for i := 0; i < 20; i++ {
		res.Failures = append(res.Failures, TestFailure{Test: fmt.Sprintf("t%d", i), Excerpt: strings.Repeat("x", 4000)})
	}
	for i := 0; i < 200; i++ {
		res.Inputs = append(res.Inputs, InputResolution{Input: fmt.Sprintf("plumber/ppl/test/file_%03d_test.exs", i), Resolution: ResMatched, Resolved: []string{fmt.Sprintf("test/file_%03d_test.exs", i)}})
	}
	Compact(res)
	b, _ := json.Marshal(res)
	if len(b) > MaxResultBytes {
		t.Errorf("result is %d bytes after Compact", len(b))
	}
	if res.Counts.ExecutedTests != 500 || res.Counts.Failed != 40 {
		t.Error("counts must survive")
	}
	if len(res.Failures) == 0 {
		t.Error("some failures must survive")
	}
}

func TestClip(t *testing.T) {
	s := "1\n2\n3\n4\n5"
	if got := clip(s, 2, 100, false); got != "1\n2" {
		t.Errorf("head clip = %q", got)
	}
	if got := clip(s, 2, 100, true); got != "4\n5" {
		t.Errorf("tail clip = %q", got)
	}
	if got := clip(strings.Repeat("a", 10), 0, 4, false); got != "aaaa" {
		t.Errorf("byte clip = %q", got)
	}
}
