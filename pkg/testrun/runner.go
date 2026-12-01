package testrun

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/testparse"
)

// Project is a Semaphore project.
type Project struct {
	ID   string
	Name string
}

// WorkflowInfo is what the workflow describe API returns that a run needs.
type WorkflowInfo struct {
	ID                string
	InitialPipelineID string
	ProjectID         string
	Branch            string
	CommitSHA         string
	CreatedAt         time.Time
}

// API is the Semaphore API access `test run` needs. cmd implements it with
// the HTTP client; tests use a fake.
type API interface {
	// ResolveProject looks a project up by name or ID.
	ResolveProject(nameOrID string) (Project, *Error)
	// ProjectsForRemote returns the projects whose repository is remoteURL,
	// and names of projects the caller can access (for PROJECT_NOT_FOUND).
	ProjectsForRemote(remoteURL string) (matches []Project, accessible []string, err *Error)
	// CreateWorkflow schedules a workflow and returns its id and initial
	// pipeline id (which may be empty).
	CreateWorkflow(req CreateRequest) (wfID, pplID string, err *Error)
	// Workflow describes a workflow. A missing one is RUN_NOT_FOUND.
	Workflow(wfID string) (WorkflowInfo, *Error)
	// Pipeline describes a pipeline with its blocks and jobs.
	Pipeline(pplID string) (*Snapshot, *Error)
	// JobReports fetches test reports for the given jobs, keyed by job id.
	JobReports(wfID, pplID string, jobIDs []string) map[string]*testparse.TestReport
	// JobFailure describes why a job failed, from its log.
	JobFailure(jobID string) *JobFailure
	// WorkflowURL and JobURL are UI links.
	WorkflowURL(wfID string) string
	JobURL(jobID string) string
}

// Clock lets tests control time.
type Clock interface {
	Now() time.Time
	Sleep(time.Duration)
}

// RealClock is the wall clock.
type RealClock struct{}

func (RealClock) Now() time.Time        { return time.Now() }
func (RealClock) Sleep(d time.Duration) { time.Sleep(d) }

// RunOptions are the inputs of `test run` (contract §3.1).
type RunOptions struct {
	Tests []string
	// Changed is nil when not given: changed mode then runs when Tests is
	// empty.
	Changed  *bool
	Include  []string
	Project  string
	Branch   string
	Commit   string
	Wait     time.Duration
	DryRun   bool
	ForceNew bool
	Push     bool
	// ConfigFile reads selective.yml from a local file instead of the
	// commit, to try a draft config. Phase 1 resolves everything on the
	// client, so CI never reads the file.
	ConfigFile string
	// StatusWaitCLI is the --wait the next steps suggest for `test status`.
	StatusWaitCLI int
}

// Runner runs the `test` commands.
type Runner struct {
	// Git is nil when the command doesn't run in a git repository.
	Git   Git
	API   API
	Clock Clock
	// Cwd is the current directory, for cwd-relative inputs.
	Cwd string
	// Cache is the local run cache; nil disables reuse.
	Cache *Cache
	// PollInterval is how often a wait polls the pipeline.
	PollInterval time.Duration
	// Remote is the git remote CI builds from.
	Remote string
}

func (r *Runner) remote() string {
	if r.Remote == "" {
		return "origin"
	}
	return r.Remote
}

func (r *Runner) interval() time.Duration {
	if r.PollInterval <= 0 {
		return 10 * time.Second
	}
	return r.PollInterval
}

// runContext carries what Run resolved, for building results.
type runContext struct {
	project  Project
	branch   string
	sha      string
	cfg      *Config
	inputs   []InputResolution
	plan     *Plan
	warnings []string
	next     NextContext
}

// Run resolves, checks and schedules a selective run, then waits up to
// opts.Wait for it (contract §3).
func (r *Runner) Run(o RunOptions) (*RunResult, *Error) {
	if r.Git == nil {
		return nil, notInGitRepo()
	}
	root, err := r.Git.RepoRoot()
	if err != nil {
		return nil, notInGitRepo()
	}
	rc := &runContext{}

	head, err := r.Git.RevParse("HEAD")
	if err != nil {
		return nil, &Error{Code: CodeCommitNotFound, Message: "The repository has no commits yet.", Fix: "Commit and push your changes, then rerun the same command.", Retry: RetryAfterFix}
	}
	rc.sha = head
	if o.Commit != "" {
		sha, err := r.Git.RevParse(o.Commit)
		if err != nil {
			return nil, &Error{Code: CodeCommitNotFound, Message: fmt.Sprintf("Commit %s is not in this repository.", o.Commit), Fix: "Pass a commit that exists locally (git fetch first if it's someone else's), or leave out --commit to test HEAD.", Retry: RetryAfterFix}
		}
		rc.sha = sha
	}
	short := shortSHA(rc.sha)

	if e := r.resolveBranch(o, rc); e != nil {
		return nil, e
	}

	project, perr := r.resolveProject(o.Project)
	if perr != nil {
		if !o.DryRun {
			return nil, perr
		}
		rc.warnings = append(rc.warnings, fmt.Sprintf("dry run: project not resolved, a real run would stop here: %s %s", perr.Code, perr.Message))
		name := o.Project
		if name == "" {
			name = "UNRESOLVED"
		}
		project = Project{ID: "UNRESOLVED", Name: name}
	}
	rc.project = project

	// Config and pipeline at the commit. Errors are reported in contract
	// order below, after the uncommitted and pushed checks.
	cfg, cfgSource, cfgErr := r.loadConfig(rc.sha, o.ConfigFile, root)
	rc.cfg = cfg
	var pipeline *Pipeline
	var pipelineErr *Error
	var tree *Tree
	tests := NormalizeInputs(o.Tests)
	changed := len(tests) == 0
	if o.Changed != nil {
		changed = *o.Changed
	}
	var changedFiles, unmapped []string
	var picks []Pick
	var includeRules []IncludeRule

	if cfgErr == nil {
		if cfgSource != "" {
			rc.warnings = append(rc.warnings, cfgSource)
		}
		rc.warnings = append(rc.warnings, cfg.Warnings...)
		pipeline, pipelineErr = r.loadPipeline(rc.sha, cfg)

		files, err := r.Git.ListFiles(rc.sha)
		if err != nil {
			return nil, &Error{Code: CodeCommitNotFound, Message: fmt.Sprintf("Can't list the files of commit %s: %v", short, err), Fix: "Check that the commit exists locally, then rerun.", Retry: RetryAfterFix}
		}
		tree = NewTree(files)
		res := &Resolver{
			Config:   cfg,
			Tree:     tree,
			CwdRel:   cwdRel(root, r.Cwd),
			RepoRoot: root,
			ShortSHA: short,
			InWorkTree: func(rel string) bool {
				_, err := statPath(filepath.Join(root, filepath.FromSlash(rel)))
				return err == nil
			},
		}
		rc.inputs = res.Resolve(tests)
		if changed {
			cf, werr := r.changed(rc.sha)
			if werr != "" {
				if len(tests) == 0 && len(o.Include) == 0 {
					return nil, &Error{Code: CodeNothingToRun, Message: "No tests were given, and the branch's changes can't be computed: " + werr + ".", Fix: "Pass the tests to run, e.g. `sem-ai test run <test file>`; `sem-ai test targets` lists what each target accepts.", Retry: RetryAfterFix}
				}
				rc.warnings = append(rc.warnings, "changed mode skipped: "+werr)
			}
			for _, f := range cf {
				changedFiles = append(changedFiles, f.Path)
			}
			mapped, um := res.ResolveChanged(cf)
			rc.inputs = append(rc.inputs, mapped...)
			unmapped = um
			if len(unmapped) > 0 && len(mapped) > 0 {
				rc.warnings = append(rc.warnings, fmt.Sprintf("changed mode: %d changed files map to no target (e.g. %s)", len(unmapped), strings.Join(clipList(unmapped, 3), ", ")))
			}
		}
		picks = res.Picks()
		var iw []string
		includeRules, iw = ExpandProfiles(cfg, o.Include)
		rc.warnings = append(rc.warnings, iw...)
	}

	// 4. Uncommitted changes under the selected targets.
	if rc.sha == head {
		if paths, err := r.Git.Uncommitted(); err == nil && len(paths) > 0 {
			var targets []*Target
			for _, p := range picks {
				targets = append(targets, p.Target)
			}
			under, other := UncommittedUnder(paths, targets)
			if len(under) > 0 {
				return nil, &Error{
					Code:    CodeUncommittedChanges,
					Message: fmt.Sprintf("%s under the selected targets' paths, so CI would test code you aren't looking at.", plural(len(under), "uncommitted change")),
					Fix:     "Commit and push them, then rerun the same command. To test uncommitted code instead, use `sem-ai testbox run`.",
					Retry:   RetryAfterFix,
					Details: map[string]any{"paths": clipList(under, 20)},
					Alternatives: []NextStep{
						{Why: "Commit and push, then rerun", CLI: "git add -A && git commit && git push"},
						{Why: "To test uncommitted code instead", CLI: "sem-ai testbox run '<test command>'", MCP: &MCPCall{Tool: "testbox_run", Args: map[string]any{}}},
					},
				}
			}
			if cfg != nil {
				for _, p := range other {
					if p == ConfigPath || p == cfg.PipelineFile {
						rc.warnings = append(rc.warnings, fmt.Sprintf("%s has uncommitted changes; the run uses the version in commit %s", p, short))
					}
				}
			}
			if len(other) > 0 {
				rc.warnings = append(rc.warnings, fmt.Sprintf("%s outside the selected targets %s not part of this run", plural(len(other), "uncommitted change"), plural2(len(other), "is", "are")))
			}
		}
	}

	// 5. HEAD pushed.
	var wouldPush string
	if pushed := r.isPushed(rc.sha, rc.branch); !pushed {
		switch {
		case o.Push && o.DryRun:
			wouldPush = fmt.Sprintf("git push %s %s:refs/heads/%s", r.remote(), short, rc.branch)
		case o.Push:
			if err := r.Git.Push(r.remote(), rc.sha, rc.branch); err != nil {
				return nil, &Error{Code: CodeHeadNotPushed, Message: fmt.Sprintf("Pushing %s to %s/%s failed: %v", short, r.remote(), rc.branch, err), Fix: fmt.Sprintf("Push it yourself (git push %s %s), then rerun the same command.", r.remote(), rc.branch), Retry: RetryAfterFix}
			}
			rc.warnings = append(rc.warnings, fmt.Sprintf("pushed %s to %s/%s", short, r.remote(), rc.branch))
		default:
			return nil, &Error{
				Code:    CodeHeadNotPushed,
				Message: fmt.Sprintf("Commit %s is not on %s/%s, and CI can only test pushed commits.", short, r.remote(), rc.branch),
				Fix:     fmt.Sprintf("git push %s %s, then rerun the same command (or add --push).", r.remote(), rc.branch),
				Retry:   RetryAfterFix,
				Alternatives: []NextStep{
					{Why: "Push, then rerun", CLI: fmt.Sprintf("git push %s %s", r.remote(), rc.branch)},
					{Why: "To test uncommitted changes instead", CLI: "sem-ai testbox run '<test command>'", MCP: &MCPCall{Tool: "testbox_run", Args: map[string]any{}}},
				},
			}
		}
	}

	// 6. Config valid at the commit.
	if cfgErr != nil {
		return nil, cfgErr
	}

	// 7. Target blocks and jobs exist in the pipeline at the commit.
	if pipelineErr != nil {
		return nil, pipelineErr
	}
	var problems []string
	for _, p := range picks {
		if msg := pipeline.CheckTarget(p.Target); msg != "" {
			problems = append(problems, msg)
		}
	}
	if len(problems) > 0 {
		return nil, &Error{
			Code:    CodeTargetNotInPipeline,
			Message: fmt.Sprintf("selective.yml names jobs that aren't in %s at commit %s: %s.", cfg.PipelineFile, short, problems[0]),
			Fix:     fmt.Sprintf("Update %s to match the pipeline (closest names are given), commit and push, then rerun.", ConfigPath),
			Retry:   RetryAfterFix,
			Details: map[string]any{"problems": problems},
		}
	}

	// 8. Inputs resolved.
	for _, in := range rc.inputs {
		if !in.Runs() {
			msg := fmt.Sprintf("not run: %s (%s)", in.Input, strings.ReplaceAll(in.Resolution, "_", " "))
			if in.Note != "" {
				msg += ": " + in.Note
			}
			rc.warnings = append(rc.warnings, msg)
		}
	}
	if len(picks) == 0 {
		switch {
		case len(tests) > 0:
			return nil, &Error{
				Code:    CodeNoTestsMatched,
				Message: fmt.Sprintf("None of the %d inputs resolved to a test target.", len(tests)),
				Fix:     "Use the suggestions in details.inputs, or run `sem-ai test targets` to see which paths each target accepts.",
				Retry:   RetryAfterFix,
				Details: map[string]any{"inputs": rc.inputs},
				Alternatives: []NextStep{
					{Why: "See which paths each target accepts", CLI: "sem-ai test targets", MCP: &MCPCall{Tool: "test_targets", Args: map[string]any{}}},
				},
			}
		case len(includeRules) == 0:
			return nil, &Error{
				Code:    CodeNothingToRun,
				Message: fmt.Sprintf("No tests were given, and none of the %d files this branch changed maps to a test target.", len(changedFiles)),
				Fix:     "Pass the tests to run explicitly, e.g. `sem-ai test run <test file>`; `sem-ai test targets` lists what each target accepts.",
				Retry:   RetryAfterFix,
				Details: map[string]any{"changed_files": clipList(changedFiles, 50)},
				Alternatives: []NextStep{
					{Why: "See which paths each target accepts", CLI: "sem-ai test targets", MCP: &MCPCall{Tool: "test_targets", Args: map[string]any{}}},
				},
			}
		default:
			rc.warnings = append(rc.warnings, "no tests selected: only the include profiles run")
		}
	}

	// 9. Size.
	plan, perr2 := BuildPlan(cfg, pipeline, picks, includeRules)
	if perr2 != nil {
		return nil, perr2
	}
	rc.plan = plan
	rc.warnings = append(rc.warnings, plan.Warnings...)

	rc.next = NextContext{Include: o.Include, StatusWaitCLI: o.StatusWaitCLI, Config: o.ConfigFile}
	if o.Project != "" {
		rc.next.Project = o.Project
	}
	if o.Branch != "" {
		rc.next.Branch = o.Branch
	}
	for _, in := range rc.inputs {
		if (in.Runs() || in.Resolution == ResNotInCommit) && !isChangedModeInput(in) {
			rc.next.Tests = append(rc.next.Tests, in.Input)
		}
	}

	req := CreateRequest{
		ProjectID:    project.ID,
		Reference:    "refs/heads/" + rc.branch,
		CommitSHA:    rc.sha,
		PipelineFile: cfg.PipelineFile,
		Parameters:   map[string]string{SelectionParam: string(plan.Encoded)},
	}
	key := IdempotencyKey(project.ID, rc.sha, plan.Encoded)

	// 10. Idempotency.
	var cached *CachedRun
	if !o.ForceNew {
		cached = r.Cache.Lookup(key, r.Clock.Now())
	}

	if o.DryRun {
		res := r.baseResult(rc)
		res.Status = "dry_run"
		res.DryRun = &DryRun{
			Request:        req,
			Endpoint:       "/api/v1alpha/plumber-workflows",
			SelectionBytes: len(plan.Encoded),
			IdempotencyKey: key,
			WouldPush:      wouldPush,
		}
		if cached != nil && (cached.Status == "" || Reusable(cached.Status, cached.Outcome)) {
			res.DryRun.WouldReuse = cached.RunID
		}
		res.Next = NextSteps(res, rc.next)
		return res, nil
	}

	if cached != nil && (cached.Status == "" || Reusable(cached.Status, cached.Outcome)) {
		res, err := r.status(cached.RunID, o.Wait, rc)
		if err == nil && Reusable(res.Status, res.Outcome) {
			res.Reused = true
			return res, nil
		}
	}

	// 11. Schedule.
	wfID, pplID, cerr := r.API.CreateWorkflow(req)
	if cerr != nil {
		return nil, cerr
	}
	r.Cache.Record(CachedRun{
		RunID: wfID, Key: key, ProjectID: project.ID, Project: project.Name,
		Branch: rc.branch, SHA: rc.sha, URL: r.API.WorkflowURL(wfID),
		CreatedAt: r.Clock.Now(), Tests: rc.next.Tests, Include: o.Include,
		Plan: plan.Targets, Selection: string(plan.Encoded), Inputs: rc.inputs, Status: StatusQueued,
	}, r.Clock.Now())

	if o.Wait <= 0 {
		res := r.baseResult(rc)
		res.RunID, res.URL, res.Status = wfID, r.API.WorkflowURL(wfID), StatusQueued
		rc.next.RunID = wfID
		res.Next = NextSteps(res, rc.next)
		return res, nil
	}
	if pplID == "" {
		if wf, err := r.API.Workflow(wfID); err == nil {
			pplID = wf.InitialPipelineID
		}
	}
	return r.finish(wfID, pplID, o.Wait, rc)
}

func isChangedModeInput(in InputResolution) bool {
	return strings.HasPrefix(in.Note, "changed ") || strings.HasPrefix(in.Note, "deleted ")
}

func (r *Runner) baseResult(rc *runContext) *RunResult {
	res := &RunResult{
		ContractVersion: ContractVersion,
		Commit:          Commit{Project: rc.project.Name, Branch: rc.branch, SHA: rc.sha},
		Plan:            []PlanTarget{},
		Inputs:          rc.inputs,
		Warnings:        append([]string{}, rc.warnings...),
	}
	if rc.plan != nil {
		res.Plan = rc.plan.Targets
	}
	if res.Inputs == nil {
		res.Inputs = []InputResolution{}
	}
	return res
}

// Status returns the result of a run, waiting up to wait for it to finish
// (contract §5).
func (r *Runner) Status(runID string, wait time.Duration, statusWaitCLI int) (*RunResult, *Error) {
	return r.status(runID, wait, &runContext{next: NextContext{StatusWaitCLI: statusWaitCLI}})
}

func (r *Runner) status(runID string, wait time.Duration, rc *runContext) (*RunResult, *Error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, runNotFound(runID)
	}
	wf, err := r.API.Workflow(runID)
	if err != nil {
		return nil, err
	}
	if rc.project.Name == "" {
		rc.project = Project{ID: wf.ProjectID, Name: wf.ProjectID}
		rc.branch, rc.sha = wf.Branch, wf.CommitSHA
		if c := r.Cache.Find(runID); c != nil {
			rc.project.Name = c.Project
			rc.plan = &Plan{Targets: c.Plan}
			if c.Selection != "" {
				_ = json.Unmarshal([]byte(c.Selection), &rc.plan.Selection)
			}
			rc.inputs = c.Inputs
			rc.next.Tests, rc.next.Include = c.Tests, c.Include
		}
	}
	return r.finish(runID, wf.InitialPipelineID, wait, rc)
}

// finish polls the run's pipeline until it is done or wait runs out, then
// builds the result.
func (r *Runner) finish(wfID, pplID string, wait time.Duration, rc *runContext) (*RunResult, *Error) {
	deadline := r.Clock.Now().Add(wait)
	var snap *Snapshot
	for {
		if pplID == "" {
			// The workflow may not have its first pipeline yet.
			if wf, err := r.API.Workflow(wfID); err == nil {
				pplID = wf.InitialPipelineID
			}
		}
		if pplID != "" {
			s, err := r.API.Pipeline(pplID)
			if err != nil && err.Code != CodeRunNotFound {
				return nil, err
			}
			if s != nil {
				snap = s
			}
		}
		if snap != nil && StatusOf(snap.State) == StatusDone {
			break
		}
		left := deadline.Sub(r.Clock.Now())
		if left <= 0 {
			break
		}
		r.Clock.Sleep(min(left, r.interval()))
	}
	if snap == nil {
		snap = &Snapshot{WorkflowID: wfID, PipelineID: pplID}
	}

	// Plan: from this call, the cache, or the run's own SEM_SELECTION.
	if (rc.plan == nil || len(rc.plan.Targets) == 0) && snap.Selection != "" {
		var cfg *Config
		if r.Git != nil && rc.sha != "" {
			if c, _, err := r.loadConfig(rc.sha, "", ""); err == nil {
				cfg = c
			}
		}
		if pts, err := PlanFromSelection(snap.Selection, cfg); err == nil {
			rc.plan = &Plan{Targets: pts}
			if len(rc.next.Tests) == 0 {
				rc.next.Tests = testsFromPlan(pts, cfg)
			}
		}
	}

	var plan []PlanTarget
	if rc.plan != nil {
		plan = rc.plan.Targets
	}

	if StatusOf(snap.State) == StatusDone {
		var include []IncludeRule
		if rc.plan != nil {
			include = rc.plan.Selection.Include
		}
		if snap.Selection != "" {
			var sel SelectionV1
			if json.Unmarshal([]byte(snap.Selection), &sel) == nil {
				include = sel.Include
			}
		}
		var ids []string
		for _, j := range ReportJobs(snap, plan, include) {
			ids = append(ids, j.ID)
		}
		reports := r.API.JobReports(wfID, snap.PipelineID, ids)
		for i := range snap.Jobs {
			j := &snap.Jobs[i]
			if rep, ok := reports[j.ID]; ok {
				j.Report = rep
			}
			if res := strings.ToLower(j.Result); res == "failed" || (res == "stopped" && strings.EqualFold(snap.ResultReason, "timeout")) {
				j.Failure = r.API.JobFailure(j.ID)
			}
		}
	}

	cl := Classify(snap, plan, r.Clock.Now(), r.API.JobURL)
	res := r.baseResult(rc)
	res.RunID, res.URL = wfID, r.API.WorkflowURL(wfID)
	res.Status, res.Outcome = cl.Status, cl.Outcome
	res.Counts, res.Failures, res.FailedJobs, res.Timing = cl.Counts, cl.Failures, cl.FailedJobs, cl.Timing
	res.Warnings = append(res.Warnings, cl.Warnings...)
	if res.Commit.Branch == "" {
		res.Commit.Branch = snap.Branch
	}
	if res.Commit.SHA == "" {
		res.Commit.SHA = snap.CommitSHA
	}

	rc.next.RunID = wfID
	if res.Outcome == OutcomeCanceled {
		if newer := r.Cache.NewerOnBranch(r.Cache.Find(wfID)); newer != nil {
			rc.next.NewerRunID = newer.RunID
		}
	}
	res.Next = NextSteps(res, rc.next)
	r.Cache.SetResult(wfID, res.Status, res.Outcome, r.Clock.Now())
	Compact(res)
	return res, nil
}

// testsFromPlan rebuilds rerun inputs from a plan: repo-relative tests for
// selected targets, target ids for whole jobs.
func testsFromPlan(plan []PlanTarget, cfg *Config) []string {
	var out []string
	for _, pt := range plan {
		var t *Target
		if cfg != nil {
			t = cfg.TargetByID(pt.Target)
		}
		if pt.Mode != ModeSelected {
			if t != nil {
				out = append(out, t.ID)
			}
			continue
		}
		for _, test := range pt.Tests {
			if t != nil {
				test = t.StripPrefix + test
			}
			out = append(out, test)
		}
	}
	return out
}

func (r *Runner) resolveBranch(o RunOptions, rc *runContext) *Error {
	branch := strings.TrimPrefix(strings.TrimSpace(o.Branch), "refs/heads/")
	if branch == "" {
		b, err := r.Git.CurrentBranch()
		if err == nil && b != "HEAD" && b != "" {
			branch = b
		} else {
			cands, _ := r.Git.RemoteBranchesContaining(r.remote(), rc.sha)
			if len(cands) == 1 {
				branch = cands[0]
				rc.warnings = append(rc.warnings, fmt.Sprintf("detached HEAD: running on %s, the only %s branch that contains %s", branch, r.remote(), shortSHA(rc.sha)))
			} else {
				e := &Error{
					Code:    CodeBranchNotDetected,
					Message: fmt.Sprintf("HEAD is detached, so the branch to run on can't be inferred (%d %s branches contain %s).", len(cands), r.remote(), shortSHA(rc.sha)),
					Fix:     "Pass --branch <name>, or check out the branch you pushed.",
					Retry:   RetryAfterFix,
				}
				if len(cands) > 0 {
					e.Details = map[string]any{"candidates": clipList(cands, 20)}
				}
				return e
			}
		}
	}
	rc.branch = branch
	return nil
}

func (r *Runner) resolveProject(nameOrID string) (Project, *Error) {
	if nameOrID != "" {
		return r.API.ResolveProject(nameOrID)
	}
	url, err := r.Git.RemoteURL(r.remote())
	if err != nil || url == "" {
		return Project{}, &Error{
			Code:    CodeProjectNotFound,
			Message: fmt.Sprintf("This repository has no %q remote, so its Semaphore project can't be found.", r.remote()),
			Fix:     "Pass --project <name>.",
			Retry:   RetryAfterFix,
		}
	}
	matches, accessible, aerr := r.API.ProjectsForRemote(url)
	if aerr != nil {
		return Project{}, aerr
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		e := &Error{
			Code:    CodeProjectNotFound,
			Message: fmt.Sprintf("No Semaphore project you can access uses this repository (%s).", url),
			Fix:     "Pass --project <name>; projects you can access are listed in details.",
			Retry:   RetryAfterFix,
		}
		if len(accessible) > 0 {
			e.Details = map[string]any{"projects": clipList(accessible, 30)}
		}
		return Project{}, e
	}
	names := make([]string, len(matches))
	for i, m := range matches {
		names[i] = m.Name
	}
	return Project{}, &Error{
		Code:    CodeProjectAmbiguous,
		Message: fmt.Sprintf("%d Semaphore projects use this repository: %s.", len(matches), strings.Join(names, ", ")),
		Fix:     "Pass --project with one of the candidates.",
		Retry:   RetryAfterFix,
		Details: map[string]any{"candidates": names},
	}
}

// loadConfig reads selective.yml from a local file or from the commit. note
// is a warning to show when the config didn't come from the commit.
func (r *Runner) loadConfig(sha, file, root string) (*Config, string, *Error) {
	if file != "" {
		data, err := readFile(file)
		if err != nil {
			return nil, "", &Error{Code: CodeNoConfig, Message: fmt.Sprintf("Can't read the config file %s: %v.", file, err), Fix: "Pass an existing file to --config, or leave it out to use .semaphore/selective.yml at the commit.", Retry: RetryAfterFix}
		}
		cfg, cerr := ParseConfig(data, file)
		return cfg, fmt.Sprintf("config read from local file %s, not from commit %s", file, shortSHA(sha)), cerr
	}
	data, ok, err := r.Git.ShowFile(sha, ConfigPath)
	if err != nil || !ok {
		return nil, "", &Error{
			Code:    CodeNoConfig,
			Message: fmt.Sprintf("Commit %s has no %s, so test paths can't be mapped to CI jobs.", shortSHA(sha), ConfigPath),
			Fix:     fmt.Sprintf("Add %s (see the selective test runs contract §9), commit and push it; `sem-ai test init` will write a first version once it exists.", ConfigPath),
			Retry:   RetryAfterFix,
			Alternatives: []NextStep{
				{Why: "Run the full workflow instead", CLI: "sem-ai workflow run", MCP: &MCPCall{Tool: "workflow_run", Args: map[string]any{}}},
			},
		}
	}
	cfg, cerr := ParseConfig(data, ConfigPath)
	return cfg, "", cerr
}

func (r *Runner) loadPipeline(sha string, cfg *Config) (*Pipeline, *Error) {
	data, ok, err := r.Git.ShowFile(sha, cfg.PipelineFile)
	if err != nil || !ok {
		return nil, &Error{
			Code:    CodeTargetNotInPipeline,
			Message: fmt.Sprintf("The pipeline file %s named by selective.yml is not in commit %s.", cfg.PipelineFile, shortSHA(sha)),
			Fix:     fmt.Sprintf("Set pipeline_file in %s to the pipeline that runs the tests, commit and push, then rerun.", ConfigPath),
			Retry:   RetryAfterFix,
		}
	}
	p, perr := ParsePipeline(data)
	if perr != nil {
		return nil, &Error{
			Code:    CodeTargetNotInPipeline,
			Message: fmt.Sprintf("Can't read blocks from %s at commit %s: %v.", cfg.PipelineFile, shortSHA(sha), perr),
			Fix:     fmt.Sprintf("Fix %s (`sem-ai yaml validate`), commit and push, then rerun.", cfg.PipelineFile),
			Retry:   RetryAfterFix,
		}
	}
	return p, nil
}

func (r *Runner) isPushed(sha, branch string) bool {
	if ok, _ := r.Git.IsAncestor(sha, "refs/remotes/"+r.remote()+"/"+branch); ok {
		return true
	}
	// The remote-tracking ref may be stale or missing; ask the remote.
	if head, err := r.Git.RemoteBranchHead(r.remote(), branch); err == nil && head != "" {
		if head == sha {
			return true
		}
		if ok, _ := r.Git.IsAncestor(sha, head); ok {
			return true
		}
	}
	return false
}

// changed returns the files the commit changed since it branched off the
// default branch. A non-empty reason means it couldn't be computed.
func (r *Runner) changed(sha string) ([]ChangedFile, string) {
	def, err := r.Git.DefaultBranch(r.remote())
	if err != nil {
		return nil, err.Error()
	}
	base, err := r.Git.MergeBase(sha, "refs/remotes/"+r.remote()+"/"+def)
	if err != nil {
		return nil, fmt.Sprintf("no merge base between %s and %s/%s", shortSHA(sha), r.remote(), def)
	}
	files, err := r.Git.ChangedFiles(base, sha)
	if err != nil {
		return nil, err.Error()
	}
	return files, ""
}

// Targets lists what `test run` can run (contract §6).
func (r *Runner) Targets(configFile, commit string) (*TargetsResult, *Error) {
	out := &TargetsResult{ContractVersion: ContractVersion, Targets: []TargetInfo{}, Profiles: []ProfileInfo{}}
	var sha string
	if r.Git != nil {
		if _, err := r.Git.RepoRoot(); err != nil {
			r.Git = nil
		}
	}
	if r.Git == nil && configFile == "" {
		return nil, notInGitRepo()
	}
	if r.Git != nil {
		rev := "HEAD"
		if commit != "" {
			rev = commit
		}
		s, err := r.Git.RevParse(rev)
		if err != nil {
			return nil, &Error{Code: CodeCommitNotFound, Message: fmt.Sprintf("Commit %s is not in this repository.", rev), Fix: "Pass a commit that exists locally, or leave out --commit.", Retry: RetryAfterFix}
		}
		sha = s
	}

	var cfg *Config
	var note string
	var cerr *Error
	if configFile != "" {
		data, err := readFile(configFile)
		if err != nil {
			return nil, &Error{Code: CodeNoConfig, Message: fmt.Sprintf("Can't read the config file %s: %v.", configFile, err), Fix: "Pass an existing file to --config.", Retry: RetryAfterFix}
		}
		cfg, cerr = ParseConfig(data, configFile)
		out.ConfigPath = configFile
		note = fmt.Sprintf("config read from local file %s, not from the commit", configFile)
	} else {
		data, ok, _ := r.Git.ShowFile(sha, ConfigPath)
		if !ok {
			out.ConfigSource = "none"
			out.Warnings = []string{fmt.Sprintf("commit %s has no %s; selective runs need one", shortSHA(sha), ConfigPath)}
			out.Next = []NextStep{
				{Why: fmt.Sprintf("Add %s (see the selective test runs contract §9), commit and push it", ConfigPath)},
				{Why: "Meanwhile, run the full workflow", CLI: "sem-ai workflow run", MCP: &MCPCall{Tool: "workflow_run", Args: map[string]any{}}},
			}
			return out, nil
		}
		cfg, cerr = ParseConfig(data, ConfigPath)
		out.ConfigPath = ConfigPath
	}
	if cerr != nil {
		return nil, cerr
	}
	out.ConfigSource = "selective.yml"
	if note != "" {
		out.Warnings = append(out.Warnings, note)
	}
	out.Warnings = append(out.Warnings, cfg.Warnings...)

	var tree *Tree
	var pipeline *Pipeline
	if r.Git != nil {
		if files, err := r.Git.ListFiles(sha); err == nil {
			tree = NewTree(files)
		}
		if p, perr := r.loadPipeline(sha, cfg); perr == nil {
			pipeline = p
		} else {
			out.Warnings = append(out.Warnings, perr.Message)
		}
	}

	for _, t := range cfg.Targets {
		ti := TargetInfo{
			ID: t.ID, Block: t.Block, Job: t.Job, Match: t.Match, Sources: t.Sources,
			SupportsLine: t.SupportsLine, AcceptsDirs: t.AcceptsDirs,
			StripPrefix: t.StripPrefix, Env: t.Env, Format: t.Format,
		}
		if ti.Sources == nil {
			ti.Sources = []string{}
		}
		ti.Example = "sem-ai test run " + exampleInput(t, tree)
		out.Targets = append(out.Targets, ti)
		if pipeline != nil {
			if msg := pipeline.CheckTarget(t); msg != "" {
				out.Warnings = append(out.Warnings, msg+" (runs selecting it fail with TARGET_NOT_IN_PIPELINE)")
			}
		}
	}
	for _, p := range cfg.Profiles {
		pi := ProfileInfo{Name: p.Name, Jobs: p.Entries, Patterns: p.Entries}
		if pipeline != nil {
			var jobs []string
			for _, rule := range p.Rules {
				m := pipeline.MatchInclude(rule)
				if len(m) == 0 {
					out.Warnings = append(out.Warnings, fmt.Sprintf("profile %s: %q matches no job in %s; it is skipped", p.Name, rule.String(), cfg.PipelineFile))
				}
				jobs = append(jobs, m...)
			}
			sort.Strings(jobs)
			pi.JobCount = len(jobs)
			pi.Jobs = clipList(jobs, 30)
		}
		out.Profiles = append(out.Profiles, pi)
	}

	if len(out.Targets) > 0 {
		ex := out.Targets[0]
		out.Next = append(out.Next, NextStep{
			Why: fmt.Sprintf("Run tests of %s (%s / %s)", ex.ID, ex.Block, ex.Job),
			CLI: ex.Example,
			MCP: &MCPCall{Tool: "test_run", Args: map[string]any{"tests": []string{strings.TrimPrefix(ex.Example, "sem-ai test run ")}}},
		})
	}
	out.Next = append(out.Next, NextStep{
		Why: "Or run the tests affected by this branch's changes",
		CLI: "sem-ai test run",
		MCP: &MCPCall{Tool: "test_run", Args: map[string]any{}},
	})
	return out, nil
}

// exampleInput picks a real test file for a target, or falls back to its
// first match pattern.
func exampleInput(t *Target, tree *Tree) string {
	if tree != nil {
		var best string
		for _, f := range tree.FilesUnder(globBase(t.Match[0])) {
			if t.IsTest(f) && (best == "" || strings.Count(f, "/") < strings.Count(best, "/") ||
				(strings.Count(f, "/") == strings.Count(best, "/") && f < best)) {
				best = f
			}
		}
		if best != "" {
			return shellQuote(best)
		}
	}
	return shellQuote(t.Match[0])
}

func notInGitRepo() *Error {
	return &Error{
		Code:    CodeNotInGitRepo,
		Message: "This command needs a git repository: the commit to test comes from git.",
		Fix:     "cd into the repository you want to test, then rerun the same command.",
		Retry:   RetryAfterFix,
	}
}

func runNotFound(id string) *Error {
	return &Error{
		Code:    CodeRunNotFound,
		Message: fmt.Sprintf("No run with id %q.", id),
		Fix:     "Use the run_id returned by `sem-ai test run`.",
		Retry:   RetryAfterFix,
	}
}

// RunNotFound is the error for an unknown run id.
func RunNotFound(id string) *Error { return runNotFound(id) }

func cwdRel(root, cwd string) string {
	if cwd == "" {
		return ""
	}
	try := func(a, b string) (string, bool) {
		rel, err := filepath.Rel(a, b)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", false
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = ""
		}
		return rel, true
	}
	if rel, ok := try(root, cwd); ok {
		return rel
	}
	er, err1 := filepath.EvalSymlinks(root)
	ec, err2 := filepath.EvalSymlinks(cwd)
	if err1 == nil && err2 == nil {
		if rel, ok := try(er, ec); ok {
			return rel
		}
	}
	return ""
}

func statPath(p string) (os.FileInfo, error) { return os.Stat(p) }

func readFile(p string) ([]byte, error) { return os.ReadFile(p) }

func plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func plural2(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
