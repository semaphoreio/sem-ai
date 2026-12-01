package testrun

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/testparse"
)

// Snapshot is the state of a run's pipeline as the API reports it, with the
// test reports and failure details the classification needs.
type Snapshot struct {
	WorkflowID       string
	PipelineID       string
	ProjectID        string
	Branch           string
	CommitSHA        string
	State            string // initializing, pending, queuing, running, stopping, done; "" before the pipeline exists
	Result           string // passed, failed, stopped, canceled
	ResultReason     string // test, malformed, stuck, deleted, internal, user, strategy, fast_failing, timeout
	ErrorDescription string
	CreatedAt        time.Time
	RunningAt        time.Time
	DoneAt           time.Time
	// Selection is the run's SEM_SELECTION value, when the API returns it.
	Selection string
	Jobs      []JobSnapshot
}

// JobSnapshot is one job of the pipeline.
type JobSnapshot struct {
	Block  string
	Name   string
	ID     string
	Status string // lowercased job status, e.g. finished, running
	Result string // passed, failed, stopped, or "" while running
	// Report is the job's parsed test report, nil when it published none.
	Report *testparse.TestReport
	// Failure details, set for failed or stopped jobs when known.
	Failure *JobFailure
}

// JobFailure describes why a job failed.
type JobFailure struct {
	Command        string
	ExitCode       *int
	Excerpt        string
	PlatformReason string
}

// StatusOf maps a pipeline state to a run status.
func StatusOf(state string) string {
	switch strings.ToLower(state) {
	case "running", "stopping":
		return StatusRunning
	case "done":
		return StatusDone
	}
	return StatusQueued
}

// jobsOf returns the snapshot jobs that belong to a plan target: the job
// itself, or its parallel copies ("Test - 1/2").
func jobsOf(snap *Snapshot, pt PlanTarget) []JobSnapshot {
	var out []JobSnapshot
	for _, j := range snap.Jobs {
		if j.Block != pt.Block {
			continue
		}
		if j.Name == pt.Job || strings.HasPrefix(j.Name, pt.Job+" - ") {
			out = append(out, j)
		}
	}
	return out
}

// targetOfJob returns the plan target id a job belongs to, or "".
func targetOfJob(plan []PlanTarget, j JobSnapshot) string {
	for _, pt := range plan {
		if j.Block == pt.Block && (j.Name == pt.Job || strings.HasPrefix(j.Name, pt.Job+" - ")) {
			return pt.Target
		}
	}
	return ""
}

const (
	maxFailures       = 20
	maxMessageBytes   = 1024
	maxExcerptBytes   = 4096
	maxExcerptLines   = 40
	failedResultLower = "failed"
)

// Classification is the outcome of a finished (or unfinished) run.
type Classification struct {
	Status     string
	Outcome    string
	Counts     *Counts
	Failures   []TestFailure
	FailedJobs []FailedJob
	Warnings   []string
	Timing     Timing
}

// Classify derives status, outcome, counts and failures from a snapshot
// (contract §4.1). When several outcomes apply, the first of tests_failed,
// job_failed, no_tests_ran, platform_error wins; canceled comes after those,
// so a run stopped after tests failed still reports the failures.
func Classify(snap *Snapshot, plan []PlanTarget, now time.Time, jobURL func(string) string) Classification {
	c := Classification{Status: StatusOf(snap.State)}
	c.Timing = timing(snap, now)
	if c.Status != StatusDone {
		return c
	}

	counts := &Counts{}
	for _, pt := range plan {
		if pt.Mode == ModeSelected {
			counts.SelectedFiles += len(pt.Tests)
		}
	}

	var failures []TestFailure
	totalFailures := 0
	for _, j := range snap.Jobs {
		if j.Report == nil {
			continue
		}
		counts.ExecutedTests += j.Report.Total
		counts.Passed += j.Report.Passed
		counts.Failed += j.Report.Failed
		counts.Skipped += j.Report.Skipped
		for _, t := range j.Report.Tests {
			if t.Status != "failed" && t.Status != "error" {
				continue
			}
			totalFailures++
			if len(failures) < maxFailures {
				failures = append(failures, testFailure(t, j, plan, jobURL))
			}
		}
		// Reports that only carry counts (some JUnit flavors) still count.
		if j.Report.Failed > 0 && countFailedTests(j.Report) == 0 {
			totalFailures += j.Report.Failed
		}
	}
	c.Counts = counts
	c.Failures = failures
	if totalFailures > len(failures) && len(failures) > 0 {
		c.Warnings = append(c.Warnings, fmt.Sprintf("%d more failed tests not shown", totalFailures-len(failures)))
	}

	// Failed jobs, split into ones the platform caused and the rest.
	var failedJobs []FailedJob
	jobFailed, platformFailed := false, false
	timedOut := strings.EqualFold(snap.ResultReason, "timeout")
	for _, j := range snap.Jobs {
		r := strings.ToLower(j.Result)
		if r != failedResultLower && !(r == "stopped" && timedOut) {
			continue
		}
		fj := FailedJob{Block: j.Block, Job: j.Name, JobURL: jobURL(j.ID)}
		if j.Failure != nil {
			fj.FailedCommand = j.Failure.Command
			fj.ExitCode = j.Failure.ExitCode
			fj.Excerpt = clip(j.Failure.Excerpt, maxExcerptLines, maxExcerptBytes, true)
			fj.PlatformReason = j.Failure.PlatformReason
		}
		if r == "stopped" && fj.Excerpt == "" {
			fj.Excerpt = "stopped: the pipeline's execution time limit was reached"
		}
		if fj.PlatformReason != "" {
			platformFailed = true
		} else {
			jobFailed = true
		}
		failedJobs = append(failedJobs, fj)
	}
	result := strings.ToLower(snap.Result)
	reason := strings.ToLower(snap.ResultReason)
	if result == failedResultLower && reason == "malformed" {
		// The pipeline never started: its YAML, or the selection transform in
		// the pre-flight check, was rejected.
		jobFailed = true
		failedJobs = append(failedJobs, FailedJob{
			Block:   "Pipeline initialization",
			Job:     "Pipeline initialization",
			Excerpt: clip(snap.ErrorDescription, maxExcerptLines, maxExcerptBytes, false),
			JobURL:  jobURL(""),
		})
	}
	c.FailedJobs = failedJobs

	// Did every selected target run tests?
	noTests := false
	if result == "passed" || (!jobFailed && totalFailures == 0) {
		for _, pt := range plan {
			jobs := jobsOf(snap, pt)
			if len(jobs) == 0 {
				if result == "passed" {
					noTests = noTests || pt.Mode == ModeSelected
					c.Warnings = append(c.Warnings, fmt.Sprintf("target %s: job %s / %s did not run", pt.Target, pt.Block, pt.Job))
				}
				continue
			}
			if pt.Mode != ModeSelected {
				continue
			}
			allPassed, executed, reported := true, 0, false
			for _, j := range jobs {
				if strings.ToLower(j.Result) != "passed" {
					allPassed = false
				}
				if j.Report != nil {
					reported = true
					executed += j.Report.Total - j.Report.Skipped
				}
			}
			if !allPassed {
				continue
			}
			switch {
			case !reported:
				c.Warnings = append(c.Warnings, fmt.Sprintf("unverified: %s publishes no test report", pt.Target))
			case executed == 0:
				noTests = true
				c.Warnings = append(c.Warnings, fmt.Sprintf("target %s ran 0 tests: the job passed but its test report is empty", pt.Target))
			}
		}
	}

	platform := platformFailed || reason == "stuck" || reason == "internal"
	canceled := (result == "stopped" || result == "canceled") && !timedOut &&
		(reason == "user" || reason == "strategy" || reason == "deleted" || reason == "")

	switch {
	case totalFailures > 0:
		c.Outcome = OutcomeTestsFailed
	case jobFailed:
		c.Outcome = OutcomeJobFailed
	case noTests:
		c.Outcome = OutcomeNoTestsRan
	case platform:
		c.Outcome = OutcomePlatformError
		if !platformFailed {
			c.Warnings = append(c.Warnings, fmt.Sprintf("the pipeline ended %s (%s)%s", result, reason, suffix(": ", snap.ErrorDescription)))
		}
	case canceled:
		c.Outcome = OutcomeCanceled
		switch reason {
		case "strategy":
			c.Warnings = append(c.Warnings, "canceled by auto_cancel: a newer run on this branch superseded it")
		case "user":
			c.Warnings = append(c.Warnings, "stopped by a person")
		}
	case result == "passed":
		c.Outcome = OutcomePassed
	default:
		// Not passed, yet nothing above explains it. Never report a false green.
		c.Outcome = OutcomePlatformError
		c.Warnings = append(c.Warnings, fmt.Sprintf("the pipeline ended %s (%s) with no failed job or test%s", result, reason, suffix(": ", snap.ErrorDescription)))
	}
	return c
}

func suffix(sep, s string) string {
	if s == "" {
		return ""
	}
	return sep + s
}

func countFailedTests(r *testparse.TestReport) int {
	n := 0
	for _, t := range r.Tests {
		if t.Status == "failed" || t.Status == "error" {
			n++
		}
	}
	return n
}

var fileLineRe = regexp.MustCompile(`([\w./-]+\.\w+):(\d+)`)

func testFailure(t testparse.TestResult, j JobSnapshot, plan []PlanTarget, jobURL func(string) string) TestFailure {
	name := t.Name
	if t.Package != "" {
		name = t.Package + " \"" + t.Name + "\""
	}
	details := t.Details
	if details == "" {
		details = t.Message
	}
	f := TestFailure{
		Test:    name,
		File:    t.File,
		Line:    t.Line,
		Message: clip(firstNonEmpty(t.Message, details), 0, maxMessageBytes, false),
		Excerpt: clip(details, maxExcerptLines, maxExcerptBytes, false),
		Target:  targetOfJob(plan, j),
		JobURL:  jobURL(j.ID),
	}
	if f.Target == "" {
		f.Target = j.Block + " / " + j.Name
	}
	if f.Line == 0 {
		// Many reporters put "file:line" in the failure body.
		for _, m := range fileLineRe.FindAllStringSubmatch(details, -1) {
			if f.File == "" || strings.HasSuffix(m[1], f.File) || strings.HasSuffix(f.File, m[1]) {
				if f.File == "" {
					f.File = m[1]
				}
				f.Line, _ = strconv.Atoi(m[2])
				break
			}
		}
	}
	return f
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// clip limits text to maxLines lines (0 = no line limit) and maxBytes bytes,
// keeping the head, or the tail when tail is set.
func clip(s string, maxLines, maxBytes int, tail bool) string {
	s = strings.TrimRight(s, "\n ")
	if maxLines > 0 {
		lines := strings.Split(s, "\n")
		if len(lines) > maxLines {
			if tail {
				lines = lines[len(lines)-maxLines:]
			} else {
				lines = lines[:maxLines]
			}
			s = strings.Join(lines, "\n")
		}
	}
	if len(s) > maxBytes {
		if tail {
			s = s[len(s)-maxBytes:]
			if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
				s = s[i+1:]
			}
		} else {
			s = s[:maxBytes]
		}
	}
	return s
}

func timing(snap *Snapshot, now time.Time) Timing {
	t := Timing{}
	if snap.CreatedAt.IsZero() {
		return t
	}
	end := now
	if StatusOf(snap.State) == StatusDone && !snap.DoneAt.IsZero() {
		end = snap.DoneAt
	}
	t.ElapsedS = int(end.Sub(snap.CreatedAt).Round(time.Second).Seconds())
	if t.ElapsedS < 0 {
		t.ElapsedS = 0
	}
	if !snap.RunningAt.IsZero() {
		q := int(snap.RunningAt.Sub(snap.CreatedAt).Round(time.Second).Seconds())
		if q >= 0 {
			t.QueuedS = &q
		}
	}
	return t
}

// ReportJobs returns the finished jobs whose test reports matter: the
// target jobs' blocks and the jobs include rules keep. Setup blocks (image
// builds) are left out: their logs are large and hold no tests. With no plan
// and no include rules, every finished job counts.
func ReportJobs(snap *Snapshot, plan []PlanTarget, include []IncludeRule) []JobSnapshot {
	targetBlocks := map[string]bool{}
	for _, pt := range plan {
		targetBlocks[pt.Block] = true
	}
	all := len(targetBlocks) == 0 && len(include) == 0
	var out []JobSnapshot
	for _, j := range snap.Jobs {
		if j.Result == "" {
			continue
		}
		keep := all || targetBlocks[j.Block]
		for _, r := range include {
			if keep {
				break
			}
			keep = MatchName(r.Block, j.Block) && (r.Job == "" || MatchName(r.Job, j.Name))
		}
		if keep {
			out = append(out, j)
		}
	}
	return out
}
