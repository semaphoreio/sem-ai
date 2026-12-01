package testrun

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Surfaces a result is returned on. Next steps carry both forms; the wait
// defaults differ (see cmd/test_run.go).
const (
	SurfaceCLI = "cli"
	SurfaceMCP = "mcp"
)

// MaxResultBytes is the size a result is trimmed to (contract §4: about
// 16 KB, details cut before counts).
const MaxResultBytes = 16 * 1024

// NextContext is what next steps need to repeat or follow up on a call.
type NextContext struct {
	RunID string
	// Tests are the inputs to repeat on a rerun.
	Tests   []string
	Include []string
	// Project and Branch are repeated when they were passed explicitly.
	Project string
	Branch  string
	// StatusWaitCLI is the --wait to suggest for `test status` on the CLI.
	StatusWaitCLI int
	// NewerRunID is a newer run on the same branch, for canceled runs.
	NewerRunID string
	// Config is a local --config file to repeat on a rerun.
	Config string
}

func (n NextContext) rerunCLI(forceNew bool) string {
	parts := []string{"sem-ai test run"}
	for _, t := range n.Tests {
		parts = append(parts, shellQuote(t))
	}
	for _, i := range n.Include {
		parts = append(parts, "--include", shellQuote(i))
	}
	if n.Project != "" {
		parts = append(parts, "--project", shellQuote(n.Project))
	}
	if n.Branch != "" {
		parts = append(parts, "--branch", shellQuote(n.Branch))
	}
	if n.Config != "" {
		parts = append(parts, "--config", shellQuote(n.Config))
	}
	if forceNew {
		parts = append(parts, "--force-new")
	}
	return strings.Join(parts, " ")
}

func (n NextContext) rerunMCP(forceNew bool) *MCPCall {
	args := map[string]any{}
	if len(n.Tests) > 0 {
		args["tests"] = n.Tests
	}
	if len(n.Include) > 0 {
		args["include"] = n.Include
	}
	if n.Project != "" {
		args["project"] = n.Project
	}
	if n.Branch != "" {
		args["branch"] = n.Branch
	}
	if n.Config != "" {
		args["config"] = n.Config
	}
	if forceNew {
		args["force-new"] = true
	}
	return &MCPCall{Tool: "test_run", Args: args}
}

func statusStep(why, runID string, cliWait int) NextStep {
	if cliWait <= 0 {
		cliWait = 100
	}
	return NextStep{
		Why: why,
		CLI: fmt.Sprintf("sem-ai test status %s --wait %d", runID, cliWait),
		MCP: &MCPCall{Tool: "test_status", Args: map[string]any{"args": runID}},
	}
}

func jobLogStep(why, jobURL string) (NextStep, bool) {
	id := jobURL[strings.LastIndex(jobURL, "/")+1:]
	if id == "" {
		return NextStep{}, false
	}
	return NextStep{
		Why: why,
		CLI: "sem-ai job log " + id,
		MCP: &MCPCall{Tool: "job_log", Args: map[string]any{"args": id}},
	}, true
}

// NextSteps builds `next` for a result. The first entry is the recommended
// step (contract §4.1).
func NextSteps(res *RunResult, n NextContext) []NextStep {
	var steps []NextStep
	rerun := NextStep{Why: "Rerun the same tests after you fix, commit and push", CLI: n.rerunCLI(false), MCP: n.rerunMCP(false)}

	if res.DryRun != nil {
		return []NextStep{{Why: "Nothing was scheduled. Run it for real", CLI: n.rerunCLI(false), MCP: n.rerunMCP(false)}}
	}
	if res.Status != StatusDone {
		return []NextStep{statusStep("The run is still going. Get its result (waits up to --wait seconds)", n.RunID, n.StatusWaitCLI)}
	}

	switch res.Outcome {
	case OutcomePassed:
		steps = append(steps, NextStep{Why: "Selected tests passed. The full suite runs when the PR is marked ready for review"})
		rerun.Why = "To check other tests, or these again after more changes, commit, push and run"
		steps = append(steps, rerun)
	case OutcomeTestsFailed:
		rerun.Why = "Fix the failure, commit, push, then rerun the same call"
		steps = append(steps, rerun)
		for _, f := range res.Failures {
			if s, ok := jobLogStep("Full log of the job with the first failure", f.JobURL); ok {
				steps = append(steps, s)
				break
			}
		}
	case OutcomeJobFailed:
		if len(res.FailedJobs) > 0 {
			fj := res.FailedJobs[0]
			why := fmt.Sprintf("%s / %s failed", fj.Block, fj.Job)
			if fj.FailedCommand != "" {
				why += fmt.Sprintf(" at `%s`", fj.FailedCommand)
			}
			if s, ok := jobLogStep(why+". Read the excerpt in failed_jobs, then the full log", fj.JobURL); ok {
				steps = append(steps, s)
			} else {
				steps = append(steps, NextStep{Why: why + ". Read the excerpt in failed_jobs"})
			}
		}
		rerun.Why = "After fixing, commit, push, then rerun the same call"
		steps = append(steps, rerun)
	case OutcomeNoTestsRan:
		steps = append(steps, NextStep{
			Why: "A selected target ran 0 tests. Check the paths, or see how the target receives tests",
			CLI: "sem-ai test targets",
			MCP: &MCPCall{Tool: "test_targets", Args: map[string]any{}},
		})
		steps = append(steps, rerun)
	case OutcomePlatformError:
		steps = append(steps, NextStep{Why: "Not your code: the platform failed. Rerun the same call with --force-new", CLI: n.rerunCLI(true), MCP: n.rerunMCP(true)})
	case OutcomeCanceled:
		if n.NewerRunID != "" {
			steps = append(steps, statusStep("Superseded by a newer run on this branch. Get its result", n.NewerRunID, n.StatusWaitCLI))
		}
		steps = append(steps, NextStep{Why: "If it wasn't superseded on purpose, rerun the same call with --force-new", CLI: n.rerunCLI(true), MCP: n.rerunMCP(true)})
	default:
		steps = append(steps, statusStep("Get the run's result", n.RunID, n.StatusWaitCLI))
	}
	return steps
}

// ExitCode is the CLI exit code for a result (contract §4.2).
func ExitCode(res *RunResult) int {
	if res.DryRun != nil {
		return ExitPassed
	}
	if res.Status != StatusDone {
		return ExitStillRunning
	}
	switch res.Outcome {
	case OutcomePassed:
		return ExitPassed
	case OutcomeTestsFailed, OutcomeJobFailed, OutcomeNoTestsRan:
		return ExitCodeFailed
	}
	return ExitNotYourCode
}

// Compact trims a result to about MaxResultBytes, cutting details before
// counts: excerpts first, then failures and failed jobs beyond the first few,
// then the list of inputs.
func Compact(res *RunResult) {
	size := func() int { b, _ := json.Marshal(res); return len(b) }
	if size() <= MaxResultBytes {
		return
	}
	for i := range res.Failures {
		res.Failures[i].Excerpt = clip(res.Failures[i].Excerpt, 10, 1024, false)
	}
	for i := range res.FailedJobs {
		res.FailedJobs[i].Excerpt = clip(res.FailedJobs[i].Excerpt, 15, 1536, true)
	}
	if size() <= MaxResultBytes {
		return
	}
	if len(res.Failures) > 5 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%d failures omitted to keep the result small", len(res.Failures)-5))
		res.Failures = res.Failures[:5]
	}
	if len(res.FailedJobs) > 5 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%d failed jobs omitted to keep the result small", len(res.FailedJobs)-5))
		res.FailedJobs = res.FailedJobs[:5]
	}
	if size() <= MaxResultBytes {
		return
	}
	// Keep inputs that need attention; drop the matched ones beyond a few.
	var keep []InputResolution
	dropped := 0
	for _, in := range res.Inputs {
		if in.Runs() && len(keep) >= 10 {
			dropped++
			continue
		}
		in.Resolved = clipList(in.Resolved, 5)
		keep = append(keep, in)
	}
	res.Inputs = keep
	if dropped > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%d resolved inputs omitted to keep the result small", dropped))
	}
	for i := range res.Plan {
		if n := len(res.Plan[i].Tests); n > 20 {
			res.Plan[i].Tests = append(res.Plan[i].Tests[:20:20], fmt.Sprintf("… %d more", n-20))
		}
	}
	for i := range res.Failures {
		res.Failures[i].Excerpt = clip(res.Failures[i].Excerpt, 3, 300, false)
	}
}

func clipList(l []string, n int) []string {
	if len(l) <= n {
		return l
	}
	return append(l[:n:n], fmt.Sprintf("… %d more", len(l)-n))
}

// shellQuote quotes s for a POSIX shell when it needs quoting.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-:@+=,%", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func formatDuration(s int) string {
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	if s < 3600 {
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh%02dm", s/3600, (s%3600)/60)
}

func planLabel(plan []PlanTarget) string {
	var ls []string
	for _, p := range plan {
		what := "whole job"
		if p.Mode == ModeSelected {
			what = plural(len(p.Tests), "selected entry")
			what = strings.Replace(what, "entrys", "entries", 1)
		}
		ls = append(ls, fmt.Sprintf("%s / %s (%s)", p.Block, p.Job, what))
	}
	if len(ls) == 0 {
		return "include profiles only"
	}
	if len(ls) > 3 {
		return strings.Join(ls[:3], ", ") + fmt.Sprintf(" +%d more", len(ls)-3)
	}
	return strings.Join(ls, ", ")
}

// headline is the first line of the text output: "STATUS  summary".
func headline(res *RunResult) string {
	label := planLabel(res.Plan)
	el := formatDuration(res.Timing.ElapsedS)
	if res.DryRun != nil {
		return fmt.Sprintf("DRY RUN  would run %s · nothing scheduled", label)
	}
	switch res.Status {
	case StatusQueued:
		return fmt.Sprintf("QUEUED  %s · %s since scheduling", label, el)
	case StatusRunning:
		return fmt.Sprintf("RUNNING  %s · %s elapsed", label, el)
	}
	c := res.Counts
	if c == nil {
		c = &Counts{}
	}
	tail := fmt.Sprintf(" · %s · %s", label, el)
	switch res.Outcome {
	case OutcomePassed:
		return fmt.Sprintf("PASSED  %d tests passed%s", c.Passed, tail)
	case OutcomeTestsFailed:
		return fmt.Sprintf("FAILED  %d of %d tests failed%s", c.Failed, c.ExecutedTests, tail)
	case OutcomeJobFailed:
		what := "a job failed"
		if len(res.FailedJobs) > 0 {
			fj := res.FailedJobs[0]
			what = fmt.Sprintf("%s / %s failed", fj.Block, fj.Job)
			if fj.FailedCommand != "" {
				what += fmt.Sprintf(" at `%s`", fj.FailedCommand)
			}
		}
		return fmt.Sprintf("JOB FAILED  %s%s", what, tail)
	case OutcomeNoTestsRan:
		return fmt.Sprintf("NO TESTS RAN  jobs passed but a selected target ran 0 tests%s", tail)
	case OutcomePlatformError:
		return fmt.Sprintf("PLATFORM ERROR  not your code; rerun with --force-new%s", tail)
	case OutcomeCanceled:
		return fmt.Sprintf("CANCELED  the run was stopped%s", tail)
	}
	return fmt.Sprintf("DONE  %s%s", res.Outcome, tail)
}

// RenderText writes the human/agent text form of a result (contract §4.3).
func RenderText(w io.Writer, res *RunResult) {
	fmt.Fprintln(w, headline(res))
	if res.RunID != "" {
		reused := ""
		if res.Reused {
			reused = "  (reused: same commit and selection)"
		}
		fmt.Fprintf(w, "Run %s  %s%s\n", res.RunID, res.URL, reused)
	}
	fmt.Fprintf(w, "Commit %s on %s (project %s)\n", shortSHA(res.Commit.SHA), res.Commit.Branch, res.Commit.Project)

	if len(res.Failures) > 0 {
		fmt.Fprintln(w)
		for _, f := range res.Failures {
			loc := f.File
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.File, f.Line)
			}
			fmt.Fprintf(w, "✗ %s   %s\n", f.Test, loc)
			body := f.Excerpt
			if body == "" {
				body = f.Message
			}
			for _, l := range strings.Split(clip(body, 12, 2048, false), "\n") {
				fmt.Fprintf(w, "    %s\n", l)
			}
		}
	}
	if len(res.FailedJobs) > 0 && res.Outcome != OutcomeTestsFailed {
		fmt.Fprintln(w)
		for _, j := range res.FailedJobs {
			head := fmt.Sprintf("✗ job %s / %s", j.Block, j.Job)
			if j.FailedCommand != "" {
				head += fmt.Sprintf(": `%s`", j.FailedCommand)
				if j.ExitCode != nil {
					head += fmt.Sprintf(" exited %d", *j.ExitCode)
				}
			}
			if j.PlatformReason != "" {
				head += " (platform: " + j.PlatformReason + ")"
			}
			fmt.Fprintln(w, head)
			for _, l := range strings.Split(clip(j.Excerpt, 15, 2048, true), "\n") {
				if l != "" {
					fmt.Fprintf(w, "    %s\n", l)
				}
			}
		}
	}

	if res.DryRun != nil || res.Status != StatusDone {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Plan:")
		for _, p := range res.Plan {
			what := "whole job"
			if p.Mode == ModeSelected {
				what = fmt.Sprintf("%d selected: %s", len(p.Tests), strings.Join(clipList(p.Tests, 8), " "))
			}
			fmt.Fprintf(w, "  %s → %s / %s  (%s)\n", p.Target, p.Block, p.Job, what)
			if p.Note != "" {
				fmt.Fprintf(w, "      %s\n", p.Note)
			}
			if len(p.SetupBlocks) > 0 {
				fmt.Fprintf(w, "      setup: %s\n", strings.Join(p.SetupBlocks, ", "))
			}
		}
	}

	if len(res.Inputs) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Inputs:")
		width := 0
		for _, in := range res.Inputs {
			width = max(width, len(in.Input))
		}
		width = min(width, 60)
		for _, in := range res.Inputs {
			fmt.Fprintf(w, "  %-*s  %s\n", width, in.Input, describeInput(in))
		}
	}

	if len(res.Warnings) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Warnings:")
		for _, wr := range res.Warnings {
			fmt.Fprintf(w, "  - %s\n", wr)
		}
	}

	if res.DryRun != nil {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "Request (not sent): POST %s\n", res.DryRun.Endpoint)
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("  ", "  ")
		_ = enc.Encode(res.DryRun.Request)
		fmt.Fprintf(w, "  %s\n", strings.TrimRight(buf.String(), "\n"))
		fmt.Fprintf(w, "SEM_SELECTION: %d of %d bytes\n", res.DryRun.SelectionBytes, MaxSelectionBytes)
		if res.DryRun.WouldPush != "" {
			fmt.Fprintf(w, "Would push first: %s\n", res.DryRun.WouldPush)
		}
		if res.DryRun.WouldReuse != "" {
			fmt.Fprintf(w, "Would reuse run %s if it is still valid\n", res.DryRun.WouldReuse)
		}
	}

	renderNext(w, res.Next)
}

func describeInput(in InputResolution) string {
	var s string
	switch in.Resolution {
	case ResMatched, ResExpanded, ResDowngraded, ResMappedFromSource:
		s = fmt.Sprintf("%s → %s", strings.ReplaceAll(in.Resolution, "_", " "), in.Target)
		if len(in.Resolved) > 0 && !(len(in.Resolved) == 1 && in.Resolved[0] == in.Input) {
			s += " (" + strings.Join(clipList(in.Resolved, 3), " ") + ")"
		}
	default:
		s = strings.ReplaceAll(in.Resolution, "_", " ")
	}
	if in.Note != "" {
		s += " — " + in.Note
	}
	if len(in.Suggestions) > 0 {
		s += "; did you mean: " + strings.Join(in.Suggestions, ", ")
	}
	return s
}

func renderNext(w io.Writer, next []NextStep) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Next:")
	for _, n := range next {
		fmt.Fprintf(w, "  %s", n.Why)
		if n.CLI != "" {
			fmt.Fprintf(w, ":\n    %s\n", n.CLI)
		} else {
			fmt.Fprintln(w)
		}
	}
}

// RenderErrorText writes the text form of an error.
func RenderErrorText(w io.Writer, e *Error) {
	fmt.Fprintf(w, "ERROR  %s: %s\n", e.Code, e.Message)
	fmt.Fprintf(w, "Fix: %s\n", e.Fix)
	if probs, ok := e.Details["problems"]; ok {
		b, _ := json.Marshal(probs)
		fmt.Fprintf(w, "Problems: %s\n", b)
	}
	for k, v := range e.Details {
		if k == "problems" {
			continue
		}
		switch vv := v.(type) {
		case []string:
			fmt.Fprintf(w, "%s:\n", k)
			for _, s := range clipList(vv, 20) {
				fmt.Fprintf(w, "  %s\n", s)
			}
		case []InputResolution:
			fmt.Fprintln(w, "Inputs:")
			for _, in := range vv {
				fmt.Fprintf(w, "  %s  %s\n", in.Input, describeInput(in))
			}
		default:
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "%s: %s\n", k, b)
		}
	}
	next := e.Alternatives
	if len(next) == 0 {
		next = []NextStep{{Why: e.Fix}}
	}
	renderNext(w, next)
}

// RenderTargetsText writes the text form of `test targets`.
func RenderTargetsText(w io.Writer, t *TargetsResult) {
	fmt.Fprintf(w, "TARGETS  %d targets, %d profiles · config: %s", len(t.Targets), len(t.Profiles), t.ConfigSource)
	if t.ConfigPath != "" {
		fmt.Fprintf(w, " (%s)", t.ConfigPath)
	}
	fmt.Fprintln(w)
	for _, tg := range t.Targets {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "%s → %s / %s\n", tg.ID, tg.Block, tg.Job)
		fmt.Fprintf(w, "  match:   %s\n", strings.Join(tg.Match, ", "))
		if len(tg.Sources) > 0 {
			fmt.Fprintf(w, "  sources: %s (a changed source runs the whole job)\n", strings.Join(tg.Sources, ", "))
		}
		var caps []string
		if tg.SupportsLine {
			caps = append(caps, "file:line")
		}
		if tg.AcceptsDirs {
			caps = append(caps, "directories")
		}
		if len(caps) == 0 {
			caps = append(caps, "files only")
		}
		recv := ""
		if tg.Env != "" {
			recv = fmt.Sprintf("; job reads %s (%s-separated", tg.Env, tg.Format)
			if tg.StripPrefix != "" {
				recv += fmt.Sprintf(", paths relative to %s", tg.StripPrefix)
			}
			recv += ")"
		}
		fmt.Fprintf(w, "  accepts: %s%s\n", strings.Join(caps, ", "), recv)
		fmt.Fprintf(w, "  example: %s\n", tg.Example)
	}
	if len(t.Profiles) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Profiles (--include NAME):")
		for _, p := range t.Profiles {
			if len(p.Patterns) > 0 {
				fmt.Fprintf(w, "  %s: %s\n", p.Name, strings.Join(p.Patterns, ", "))
				ex := p.Jobs
				if len(ex) > 4 {
					ex = ex[:4]
				}
				fmt.Fprintf(w, "      matches %s, e.g. %s (each runs only where a full run would)\n", plural(p.JobCount, "job"), strings.Join(ex, ", "))
				continue
			}
			fmt.Fprintf(w, "  %s: %s\n", p.Name, strings.Join(p.Jobs, ", "))
		}
	}
	if len(t.Warnings) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Warnings:")
		for _, wr := range t.Warnings {
			fmt.Fprintf(w, "  - %s\n", wr)
		}
	}
	renderNext(w, t.Next)
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
