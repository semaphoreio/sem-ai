package testrun

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/testparse"
)

// ---- temp git repos ----

type testRepo struct {
	t      *testing.T
	dir    string
	origin string
}

// isolateGit keeps the user's git config (signing, hooks, aliases) out of
// the tests.
func isolateGit(t *testing.T) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
}

func sampleRepoFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, f := range sampleFiles {
		files[f] = "# " + f + "\n"
	}
	for name, src := range map[string]string{".semaphore/selective.yml": "testdata/selective.yml", ".semaphore/semaphore.yml": "testdata/semaphore.yml"} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(data)
	}
	return files
}

// newTestRepo creates a bare origin and a clone with files committed and
// pushed on main, then checks out and pushes feature-x.
func newTestRepo(t *testing.T, files map[string]string) *testRepo {
	t.Helper()
	isolateGit(t)
	base := t.TempDir()
	r := &testRepo{t: t, dir: filepath.Join(base, "work"), origin: filepath.Join(base, "origin.git")}
	r.run(base, "init", "-q", "--bare", "-b", "main", r.origin)
	r.run(base, "init", "-q", "-b", "main", r.dir)
	r.git("remote", "add", "origin", r.origin)
	for p, c := range files {
		r.write(p, c)
	}
	r.commit("initial")
	r.git("push", "-q", "-u", "origin", "main")
	r.git("checkout", "-q", "-b", "feature-x")
	r.write("plumber/ppl/test/actions_test.exs", "# changed on feature-x\n")
	r.commit("feature work")
	r.git("push", "-q", "-u", "origin", "feature-x")
	return r
}

func (r *testRepo) run(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *testRepo) git(args ...string) string { return r.run(r.dir, args...) }

func (r *testRepo) write(p, content string) {
	r.t.Helper()
	full := filepath.Join(r.dir, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRepo) commit(msg string) string {
	r.git("add", "-A")
	r.git("commit", "-q", "--no-verify", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

func (r *testRepo) head() string { return r.git("rev-parse", "HEAD") }

// ---- fakes ----

type fakeClock struct {
	now    time.Time
	slept  time.Duration
	sleeps int
}

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) Sleep(d time.Duration) {
	c.now = c.now.Add(d)
	c.slept += d
	c.sleeps++
}

type fakeAPI struct {
	clock         *fakeClock
	remoteMatches []Project
	accessible    []string
	createErr     *Error
	created       []CreateRequest
	workflows     map[string]WorkflowInfo
	// script returns the pipeline snapshot for a pipeline id on its nth
	// describe call.
	script        func(pplID string, n int) *Snapshot
	describeCalls map[string]int
	reports       map[string]*testparse.TestReport
	failures      map[string]*JobFailure
}

func newFakeAPI(clock *fakeClock) *fakeAPI {
	return &fakeAPI{
		clock:         clock,
		remoteMatches: []Project{{ID: "proj-1", Name: "semaphore"}},
		workflows:     map[string]WorkflowInfo{},
		describeCalls: map[string]int{},
		reports:       map[string]*testparse.TestReport{},
		failures:      map[string]*JobFailure{},
		script: func(pplID string, n int) *Snapshot {
			return &Snapshot{State: "running", CreatedAt: clock.now}
		},
	}
}

func (f *fakeAPI) ResolveProject(nameOrID string) (Project, *Error) {
	for _, p := range f.remoteMatches {
		if p.Name == nameOrID || p.ID == nameOrID {
			return p, nil
		}
	}
	return Project{}, &Error{Code: CodeProjectNotFound, Message: "no project " + nameOrID, Fix: "pass --project", Retry: RetryAfterFix}
}

func (f *fakeAPI) ProjectsForRemote(string) ([]Project, []string, *Error) {
	return f.remoteMatches, f.accessible, nil
}

func (f *fakeAPI) CreateWorkflow(req CreateRequest) (string, string, *Error) {
	if f.createErr != nil {
		return "", "", f.createErr
	}
	f.created = append(f.created, req)
	n := len(f.created)
	wf, ppl := fmt.Sprintf("wf-%d", n), fmt.Sprintf("ppl-%d", n)
	f.workflows[wf] = WorkflowInfo{ID: wf, InitialPipelineID: ppl, ProjectID: req.ProjectID, Branch: strings.TrimPrefix(req.Reference, "refs/heads/"), CommitSHA: req.CommitSHA, CreatedAt: f.clock.now}
	return wf, ppl, nil
}

func (f *fakeAPI) Workflow(id string) (WorkflowInfo, *Error) {
	w, ok := f.workflows[id]
	if !ok {
		return WorkflowInfo{}, RunNotFound(id)
	}
	return w, nil
}

func (f *fakeAPI) Pipeline(pplID string) (*Snapshot, *Error) {
	f.describeCalls[pplID]++
	s := f.script(pplID, f.describeCalls[pplID])
	cp := *s
	cp.PipelineID = pplID
	cp.Jobs = append([]JobSnapshot{}, s.Jobs...)
	return &cp, nil
}

func (f *fakeAPI) JobReports(_, _ string, ids []string) map[string]*testparse.TestReport {
	out := map[string]*testparse.TestReport{}
	for _, id := range ids {
		if r, ok := f.reports[id]; ok {
			out[id] = r
		}
	}
	return out
}

func (f *fakeAPI) JobFailure(id string) *JobFailure { return f.failures[id] }
func (f *fakeAPI) WorkflowURL(id string) string     { return "https://org.example.com/workflows/" + id }
func (f *fakeAPI) JobURL(id string) string          { return "https://org.example.com/jobs/" + id }

func newRunner(t *testing.T, repo *testRepo, api *fakeAPI, clock *fakeClock) *Runner {
	t.Helper()
	g := ExecGit{Dir: repo.dir}
	dir, err := g.CommonDir()
	if err != nil {
		t.Fatal(err)
	}
	return &Runner{Git: g, API: api, Clock: clock, Cwd: repo.dir, Cache: LoadCache(CachePath(dir)), PollInterval: 10 * time.Second}
}

func setup(t *testing.T) (*testRepo, *fakeAPI, *fakeClock, *Runner) {
	repo := newTestRepo(t, sampleRepoFiles(t))
	clock := &fakeClock{now: t0}
	api := newFakeAPI(clock)
	return repo, api, clock, newRunner(t, repo, api, clock)
}

func passedSnapshot(clock *fakeClock) *Snapshot {
	return &Snapshot{
		State: "done", Result: "passed", CreatedAt: t0, RunningAt: t0.Add(5 * time.Second), DoneAt: clock.now,
		Jobs: []JobSnapshot{
			{Block: "Ppl: Provision Test Image", Name: "Build test image", ID: "j-setup", Result: "passed"},
			{Block: "Ppl: QA", Name: "Credo", ID: "j-credo", Result: "passed"},
			{Block: "Ppl: QA", Name: "Test", ID: "j-test", Result: "passed"},
		},
	}
}

func wantErr(t *testing.T, err *Error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got no error", code)
	}
	if err.Code != code {
		t.Fatalf("expected %s, got %s: %s (fix: %s)", code, err.Code, err.Message, err.Fix)
	}
	if err.Fix == "" || err.Message == "" || err.Retry == "" {
		t.Errorf("errors must say what is wrong and how to fix it: %+v", err)
	}
}

// ---- tests ----

func TestRunSchedulesAndWaits(t *testing.T) {
	repo, api, clock, r := setup(t)
	api.reports["j-test"] = &testparse.TestReport{Total: 3, Passed: 3}
	api.script = func(_ string, n int) *Snapshot {
		if n < 3 {
			return &Snapshot{State: "running", CreatedAt: t0}
		}
		return passedSnapshot(clock)
	}

	res, err := r.Run(RunOptions{
		Tests:   []string{"plumber/ppl/test/actions_test.exs test/ppl_blocks/"},
		Include: []string{"lint"},
		Wait:    100 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(api.created) != 1 {
		t.Fatalf("created %d runs", len(api.created))
	}
	req := api.created[0]
	if req.ProjectID != "proj-1" || req.Reference != "refs/heads/feature-x" || req.CommitSHA != repo.head() || req.PipelineFile != ".semaphore/semaphore.yml" {
		t.Errorf("request = %+v", req)
	}
	wantSel := `{"v":1,"targets":[{"block":"Ppl: QA","job":"Test","mode":"selected","tests":["test/actions_test.exs","test/ppl_blocks"],"env":"TEST_FILE","with_jobs":["Credo"]}],"include":[{"block":"*: QA","job":"Credo"},{"block":"*: QA","job":"Lint"}]}`
	if req.Parameters[SelectionParam] != wantSel {
		t.Errorf("SEM_SELECTION =\n%s\nwant\n%s", req.Parameters[SelectionParam], wantSel)
	}
	if res.Status != StatusDone || res.Outcome != OutcomePassed || res.RunID != "wf-1" || res.Reused || ExitCode(res) != ExitPassed {
		t.Errorf("result = %+v", res)
	}
	if res.Commit != (Commit{Project: "semaphore", Branch: "feature-x", SHA: repo.head()}) {
		t.Errorf("commit = %+v", res.Commit)
	}
	if len(res.Inputs) != 2 || res.Inputs[1].Note == "" {
		t.Errorf("inputs = %+v", res.Inputs)
	}
	if res.Counts.ExecutedTests != 3 || res.Counts.SelectedFiles != 2 {
		t.Errorf("counts = %+v", res.Counts)
	}
	if clock.sleeps != 2 || clock.slept != 20*time.Second {
		t.Errorf("polled %d times for %s", clock.sleeps, clock.slept)
	}
	if res.ContractVersion != "1" || len(res.Next) == 0 || res.Warnings == nil {
		t.Errorf("contract envelope: %+v", res)
	}
	b, _ := json.Marshal(res)
	for _, key := range []string{`"plan":[`, `"inputs":[`, `"timing":{`, `"next":[`, `"warnings":[`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("JSON missing %s: %s", key, b)
		}
	}
}

func TestRunWaitZeroReturnsQueued(t *testing.T) {
	_, api, _, r := setup(t)
	res, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}, StatusWaitCLI: 100})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusQueued || ExitCode(res) != ExitStillRunning || len(api.describeCalls) != 0 {
		t.Errorf("status = %s, describes = %v", res.Status, api.describeCalls)
	}
	if res.Next[0].CLI != "sem-ai test status wf-1 --wait 100" || res.Next[0].MCP.Tool != "test_status" || res.Next[0].MCP.Args["args"] != "wf-1" {
		t.Errorf("next = %+v", res.Next[0])
	}
}

func TestRunStillRunningAfterWait(t *testing.T) {
	_, _, clock, r := setup(t)
	res, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}, Wait: 25 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusRunning || ExitCode(res) != ExitStillRunning {
		t.Errorf("status = %s", res.Status)
	}
	if clock.slept != 25*time.Second {
		t.Errorf("waited %s, want exactly the 25 s asked for", clock.slept)
	}
}

func TestRunDryRunSendsNothing(t *testing.T) {
	repo, api, _, r := setup(t)
	repo.write("plumber/ppl/test/actions_test.exs", "# local commit\n")
	sha := repo.commit("not pushed")
	res, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs:3"}, DryRun: true, Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(api.created) != 0 {
		t.Fatal("a dry run must not schedule anything")
	}
	if res.DryRun == nil || res.DryRun.Request.CommitSHA != sha || res.DryRun.Request.Parameters[SelectionParam] == "" || res.DryRun.Endpoint != "/api/v1alpha/plumber-workflows" {
		t.Errorf("dry run = %+v", res.DryRun)
	}
	if !strings.HasPrefix(res.DryRun.WouldPush, "git push origin") {
		t.Errorf("would push = %q", res.DryRun.WouldPush)
	}
	if pushed := repo.run(repo.origin, "rev-parse", "refs/heads/feature-x"); pushed == sha {
		t.Error("a dry run must not push")
	}
	if ExitCode(res) != ExitPassed || res.Next[0].CLI == "" {
		t.Errorf("exit %d, next %+v", ExitCode(res), res.Next)
	}
}

func TestRunReusesIdenticalRun(t *testing.T) {
	_, api, clock, r := setup(t)
	opts := RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}}
	if _, err := r.Run(opts); err != nil {
		t.Fatal(err)
	}
	clock.now = clock.now.Add(time.Minute)
	res, err := r.Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reused || res.RunID != "wf-1" || len(api.created) != 1 {
		t.Errorf("second identical call must reuse wf-1: reused=%v run=%s created=%d", res.Reused, res.RunID, len(api.created))
	}

	// A different selection is a new run.
	if res, _ := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/foo_test.exs"}}); res.Reused || len(api.created) != 2 {
		t.Errorf("different selection must not reuse: %+v", res)
	}

	// --force-new skips reuse.
	opts.ForceNew = true
	if res, _ := r.Run(opts); res.Reused || len(api.created) != 3 {
		t.Errorf("force_new must schedule: reused=%v created=%d", res.Reused, len(api.created))
	}
}

func TestRunDoesNotReusePlatformErrors(t *testing.T) {
	_, api, clock, r := setup(t)
	api.script = func(string, int) *Snapshot {
		return &Snapshot{State: "done", Result: "failed", ResultReason: "stuck", CreatedAt: t0, DoneAt: clock.now}
	}
	opts := RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}, Wait: time.Second}
	res, err := r.Run(opts)
	if err != nil || res.Outcome != OutcomePlatformError {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	res, _ = r.Run(opts)
	if res.Reused || len(api.created) != 2 {
		t.Errorf("platform errors are never reused: reused=%v created=%d", res.Reused, len(api.created))
	}
}

func TestRunReusesFailedTestsWithin24h(t *testing.T) {
	_, api, clock, r := setup(t)
	api.reports["j-test"] = &testparse.TestReport{Total: 1, Failed: 1, Tests: []testparse.TestResult{{Name: "t", Status: "failed", Message: "boom"}}}
	api.script = func(string, int) *Snapshot {
		s := passedSnapshot(clock)
		s.Result = "failed"
		s.Jobs[2].Result = "failed"
		return s
	}
	opts := RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}, Wait: time.Second}
	if res, _ := r.Run(opts); res.Outcome != OutcomeTestsFailed {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	clock.now = clock.now.Add(23 * time.Hour)
	if res, _ := r.Run(opts); !res.Reused {
		t.Error("a tests_failed run within 24 h is reused")
	}
	clock.now = clock.now.Add(2 * time.Hour)
	if res, _ := r.Run(opts); res.Reused {
		t.Error("after 24 h a new run is scheduled")
	}
}

func TestRunUncommittedChanges(t *testing.T) {
	repo, api, _, r := setup(t)
	repo.write("plumber/ppl/lib/ppl/actions.ex", "# edited, not committed\n")
	_, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeUncommittedChanges)
	if paths := err.Details["paths"].([]string); !reflect.DeepEqual(paths, []string{"plumber/ppl/lib/ppl/actions.ex"}) {
		t.Errorf("paths = %q", paths)
	}
	if err.ExitCode() != ExitBadCall || len(api.created) != 0 {
		t.Error("nothing is scheduled; exit 2")
	}

	// The same change doesn't block a run of another target.
	res, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}})
	if err != nil {
		t.Fatalf("changes outside the selected targets only warn: %v", err)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "1 uncommitted change outside the selected targets is not part of this run") {
		t.Errorf("warnings = %q", res.Warnings)
	}
}

func TestRunNewTestFileNotCommitted(t *testing.T) {
	repo, _, _, r := setup(t)
	repo.write("plumber/ppl/test/new_test.exs", "# new\n")

	_, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/new_test.exs"}})
	wantErr(t, err, CodeNoTestsMatched)
	inputs := err.Details["inputs"].([]InputResolution)
	if inputs[0].Resolution != ResNotInCommit {
		t.Errorf("inputs = %+v", inputs)
	}

	// With another test of the same target, the untracked file is an
	// uncommitted change under that target.
	_, err = r.Run(RunOptions{Tests: []string{"plumber/ppl/test/new_test.exs", "plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeUncommittedChanges)
}

func TestRunHeadNotPushed(t *testing.T) {
	repo, api, _, r := setup(t)
	repo.write("plumber/ppl/test/actions_test.exs", "# local\n")
	sha := repo.commit("local only")

	_, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeHeadNotPushed)
	if !strings.Contains(err.Fix, "git push origin feature-x") || !strings.Contains(err.Fix, "--push") {
		t.Errorf("fix = %q", err.Fix)
	}

	res, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}, Push: true})
	if err != nil {
		t.Fatalf("--push: %v", err)
	}
	if got := repo.run(repo.origin, "rev-parse", "refs/heads/feature-x"); got != sha {
		t.Errorf("origin/feature-x = %s, want %s", got, sha)
	}
	if len(api.created) != 1 || !strings.Contains(strings.Join(res.Warnings, "\n"), "pushed") {
		t.Errorf("warnings = %q", res.Warnings)
	}
}

func TestRunCheckOrder(t *testing.T) {
	repo, _, _, r := setup(t)
	// Unpushed commit that breaks the config, plus an uncommitted change
	// under ppl: the uncommitted check comes first, then pushed.
	repo.write("plumber/ppl/lib/ppl/actions.ex", "# edited\n")
	_, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeUncommittedChanges)

	repo.git("checkout", "--", "plumber/ppl/lib/ppl/actions.ex")
	repo.write(".semaphore/selective.yml", "version: v1\ntargets: oops\n")
	repo.commit("break config")
	_, err = r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeHeadNotPushed)

	repo.git("push", "-q", "origin", "feature-x")
	_, err = r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeConfigInvalid)
	if !strings.Contains(err.Fix, ".semaphore/selective.yml at line 2") {
		t.Errorf("fix = %q", err.Fix)
	}
}

func TestRunReadsConfigAtCommit(t *testing.T) {
	repo, api, _, r := setup(t)
	repo.write(".semaphore/selective.yml", "broken: [\n")
	res, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}})
	if err != nil {
		t.Fatalf("an uncommitted config edit must not be used: %v", err)
	}
	if len(api.created) != 1 || !strings.Contains(strings.Join(res.Warnings, "\n"), ".semaphore/selective.yml has uncommitted changes") {
		t.Errorf("warnings = %q", res.Warnings)
	}
}

func TestRunNoConfig(t *testing.T) {
	files := sampleRepoFiles(t)
	delete(files, ".semaphore/selective.yml")
	repo := newTestRepo(t, files)
	clock := &fakeClock{now: t0}
	api := newFakeAPI(clock)
	r := newRunner(t, repo, api, clock)

	_, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}})
	wantErr(t, err, CodeNoConfig)
	if len(err.Alternatives) == 0 {
		t.Error("NO_CONFIG offers the full workflow as an alternative")
	}

	// A local draft works, and says so.
	res, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}, ConfigFile: "testdata/selective.yml", DryRun: true})
	if err != nil {
		t.Fatalf("--config: %v", err)
	}
	if !strings.Contains(res.Warnings[0], "config read from local file testdata/selective.yml") {
		t.Errorf("warnings = %q", res.Warnings)
	}
	if !strings.Contains(res.Next[0].CLI, "--config testdata/selective.yml") {
		t.Errorf("the rerun must repeat --config: %q", res.Next[0].CLI)
	}
}

func TestRunTargetNotInPipeline(t *testing.T) {
	files := sampleRepoFiles(t)
	files[".semaphore/semaphore.yml"] = strings.Replace(files[".semaphore/semaphore.yml"], `- name: "Test"`, `- name: "Unit tests"`, 1)
	repo := newTestRepo(t, files)
	clock := &fakeClock{now: t0}
	r := newRunner(t, repo, newFakeAPI(clock), clock)

	_, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeTargetNotInPipeline)
	if !strings.Contains(err.Message, `job "Test" is not in block "Ppl: QA"`) {
		t.Errorf("message = %q", err.Message)
	}

	// Targets that aren't selected don't matter.
	if _, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}, DryRun: true}); err != nil {
		t.Errorf("an unrelated stale target must not block: %v", err)
	}
}

func TestRunNoTestsMatched(t *testing.T) {
	_, api, _, r := setup(t)
	_, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/action_test.exs", "creates a pipeline"}})
	wantErr(t, err, CodeNoTestsMatched)
	inputs := err.Details["inputs"].([]InputResolution)
	if len(inputs) != 2 || inputs[0].Suggestions[0] != "plumber/ppl/test/actions_test.exs" || inputs[1].Resolution != ResUnsupported {
		t.Errorf("inputs = %+v", inputs)
	}
	if len(api.created) != 0 {
		t.Error("nothing scheduled")
	}
}

func TestRunPartialResolutionGoesAhead(t *testing.T) {
	_, api, _, r := setup(t)
	res, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs", "plumber/ppl/test/nope_test.exs"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(api.created) != 1 || !strings.Contains(strings.Join(res.Warnings, "\n"), "not run: plumber/ppl/test/nope_test.exs (unmatched)") {
		t.Errorf("warnings = %q", res.Warnings)
	}
}

func TestRunChangedMode(t *testing.T) {
	repo, api, _, r := setup(t)
	repo.write("plumber/ppl/lib/ppl/actions.ex", "# changed source\n")
	repo.write("front/test/foo_test.exs", "# changed test\n")
	repo.write("docs/README.md", "# docs\n")
	repo.commit("more work")
	repo.git("push", "-q", "origin", "feature-x")

	res, err := r.Run(RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var sel SelectionV1
	_ = json.Unmarshal([]byte(api.created[0].Parameters[SelectionParam]), &sel)
	if len(sel.Targets) != 2 || sel.Targets[0].Mode != ModeWholeJob || sel.Targets[1].Mode != ModeSelected || !reflect.DeepEqual(sel.Targets[1].Tests, []string{"test/foo_test.exs"}) {
		t.Errorf("selection = %+v", sel)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "1 changed files map to no target") {
		t.Errorf("warnings = %q", res.Warnings)
	}
	// Changed-mode inputs are not repeated on a rerun: a plain rerun
	// recomputes them.
	dry, _ := r.Run(RunOptions{DryRun: true})
	if dry.Next[0].CLI != "sem-ai test run" {
		t.Errorf("next = %+v", dry.Next)
	}
}

func TestRunNothingToRun(t *testing.T) {
	files := sampleRepoFiles(t)
	repo := newTestRepo(t, files)
	repo.git("reset", "-q", "--hard", "main")
	repo.write("docs/README.md", "# only docs\n")
	repo.commit("docs")
	repo.git("push", "-q", "-f", "origin", "feature-x")
	clock := &fakeClock{now: t0}
	r := newRunner(t, repo, newFakeAPI(clock), clock)

	_, err := r.Run(RunOptions{})
	wantErr(t, err, CodeNothingToRun)
	if got := err.Details["changed_files"].([]string); !reflect.DeepEqual(got, []string{"docs/README.md"}) {
		t.Errorf("changed files = %q", got)
	}

	// With a profile, changed mode finding nothing still runs the profile.
	res, err := r.Run(RunOptions{Include: []string{"lint"}, DryRun: true})
	if err != nil {
		t.Fatalf("include-only run: %v", err)
	}
	if len(res.Plan) != 0 || !strings.Contains(res.DryRun.Request.Parameters[SelectionParam], `"targets":[]`) {
		t.Errorf("plan = %+v, request = %+v", res.Plan, res.DryRun.Request)
	}
}

func TestRunDetachedHead(t *testing.T) {
	repo, api, _, r := setup(t)
	repo.git("checkout", "-q", "--detach", "HEAD")
	res, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	if err != nil {
		t.Fatal(err)
	}
	if api.created[0].Reference != "refs/heads/feature-x" || !strings.Contains(res.Warnings[0], "detached HEAD") {
		t.Errorf("reference = %s, warnings = %q", api.created[0].Reference, res.Warnings)
	}

	repo.git("checkout", "-q", "--detach", "main")
	repo.git("push", "-q", "origin", "main:refs/heads/other")
	_, err = r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	wantErr(t, err, CodeBranchNotDetected)
}

func TestRunCwdRelative(t *testing.T) {
	repo, api, _, r := setup(t)
	r.Cwd = filepath.Join(repo.dir, "plumber", "ppl")
	if _, err := r.Run(RunOptions{Tests: []string{"test/foo_test.exs"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(api.created[0].Parameters[SelectionParam], `"block":"Ppl: QA"`) {
		t.Errorf("cwd-relative input must resolve to ppl, not be ambiguous: %s", api.created[0].Parameters[SelectionParam])
	}
}

func TestRunProjectErrors(t *testing.T) {
	_, api, _, r := setup(t)
	api.remoteMatches = nil
	api.accessible = []string{"a", "b"}
	_, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}})
	wantErr(t, err, CodeProjectNotFound)
	if !reflect.DeepEqual(err.Details["projects"], []string{"a", "b"}) {
		t.Errorf("details = %v", err.Details)
	}

	api.remoteMatches = []Project{{ID: "1", Name: "semaphore"}, {ID: "2", Name: "other-project"}}
	_, err = r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}})
	wantErr(t, err, CodeProjectAmbiguous)

	if _, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}, Project: "other-project"}); err != nil || api.created[0].ProjectID != "2" {
		t.Fatalf("--project picks one: %v", err)
	}
	res, _ := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}, Project: "other-project", DryRun: true, ForceNew: true})
	if !strings.Contains(res.Next[0].CLI, "--project other-project") {
		t.Errorf("rerun repeats --project: %q", res.Next[0].CLI)
	}

	// A dry run reports the project problem as a warning and still shows the plan.
	api.remoteMatches = nil
	res, err = r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}, DryRun: true})
	if err != nil || !strings.Contains(res.Warnings[0], "PROJECT_NOT_FOUND") || res.DryRun.Request.ProjectID != "UNRESOLVED" {
		t.Errorf("dry run: err = %v, warnings = %q", err, res.Warnings)
	}
}

func TestRunCreateErrors(t *testing.T) {
	_, api, _, r := setup(t)
	api.createErr = &Error{Code: CodeRateLimited, Message: "slow down", Fix: "wait", Retry: RetrySameCall}
	_, err := r.Run(RunOptions{Tests: []string{"front/test/foo_test.exs"}})
	wantErr(t, err, CodeRateLimited)
	if err.ExitCode() != ExitNotYourCode {
		t.Errorf("RATE_LIMITED exits 3")
	}
}

func TestNotInGitRepo(t *testing.T) {
	r := &Runner{Clock: &fakeClock{now: t0}}
	_, err := r.Run(RunOptions{})
	wantErr(t, err, CodeNotInGitRepo)
	_, err = r.Targets("", "")
	wantErr(t, err, CodeNotInGitRepo)
}

func TestStatus(t *testing.T) {
	_, api, clock, r := setup(t)
	if _, err := r.Status("nope", 0, 100); err == nil || err.Code != CodeRunNotFound {
		t.Fatalf("err = %v", err)
	}

	res, err := r.Run(RunOptions{Tests: []string{"plumber/ppl/test/actions_test.exs"}})
	if err != nil {
		t.Fatal(err)
	}
	api.reports["j-test"] = &testparse.TestReport{Total: 1, Passed: 1}
	api.script = func(_ string, n int) *Snapshot {
		if n == 1 {
			return &Snapshot{State: "running", CreatedAt: t0}
		}
		return passedSnapshot(clock)
	}
	st, err := r.Status(res.RunID, 30*time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != StatusDone || st.Outcome != OutcomePassed || st.RunID != res.RunID {
		t.Errorf("status = %+v", st)
	}
	if len(st.Inputs) != 1 || st.Inputs[0].Input != "plumber/ppl/test/actions_test.exs" || len(st.Plan) != 1 {
		t.Errorf("status restores inputs and plan from the cache: %+v %+v", st.Inputs, st.Plan)
	}
	if st.Commit.Project != "semaphore" {
		t.Errorf("commit = %+v", st.Commit)
	}
}

func TestStatusWithoutCacheUsesSelection(t *testing.T) {
	_, api, clock, r := setup(t)
	api.workflows["wf-x"] = WorkflowInfo{ID: "wf-x", InitialPipelineID: "ppl-x", ProjectID: "proj-1", Branch: "feature-x", CommitSHA: "abc"}
	api.reports["j-test"] = &testparse.TestReport{Total: 1, Passed: 1}
	api.script = func(string, int) *Snapshot {
		s := passedSnapshot(clock)
		s.Selection = `{"v":1,"targets":[{"block":"Ppl: QA","job":"Test","mode":"selected","tests":["test/actions_test.exs"],"env":"TEST_FILE"}]}`
		return s
	}
	st, err := r.Status("wf-x", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Plan) != 1 || st.Plan[0].Block != "Ppl: QA" || st.Outcome != OutcomePassed {
		t.Errorf("plan = %+v outcome = %s", st.Plan, st.Outcome)
	}
}

func TestTargets(t *testing.T) {
	_, _, _, r := setup(t)
	res, err := r.Targets("", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.ConfigSource != "selective.yml" || len(res.Targets) != 3 || len(res.Profiles) != 2 {
		t.Fatalf("targets = %+v", res)
	}
	ppl := res.Targets[0]
	if ppl.ID != "ppl" || ppl.Example != "sem-ai test run plumber/ppl/test/actions_test.exs" || !ppl.SupportsLine || !ppl.AcceptsDirs {
		t.Errorf("ppl = %+v", ppl)
	}
	if res.Targets[2].Sources == nil || res.Targets[2].Format != FormatNewline {
		t.Errorf("guard = %+v", res.Targets[2])
	}
	lint := res.Profiles[0]
	if !reflect.DeepEqual(lint.Jobs, []string{"Docs: QA / Lint", "Guard: QA / Lint", "Ppl: QA / Credo"}) || !reflect.DeepEqual(lint.Patterns, []string{"*: QA/Credo", "*: QA/Lint"}) || lint.JobCount != 3 {
		t.Errorf("lint = %+v", lint)
	}
	if strings.Contains(strings.Join(res.Warnings, "\n"), "profile checks") {
		t.Errorf("checks matches Ppl: Deployment Preconditions / Check code, so no warning: %q", res.Warnings)
	}
	if len(res.Next) == 0 || res.Next[0].CLI != ppl.Example {
		t.Errorf("next = %+v", res.Next)
	}
}

func TestTargetsWithoutConfig(t *testing.T) {
	files := sampleRepoFiles(t)
	delete(files, ".semaphore/selective.yml")
	repo := newTestRepo(t, files)
	clock := &fakeClock{now: t0}
	r := newRunner(t, repo, newFakeAPI(clock), clock)
	res, err := r.Targets("", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.ConfigSource != "none" || len(res.Targets) != 0 || len(res.Next) == 0 {
		t.Errorf("res = %+v", res)
	}
}

// TestSelectionAcceptedBySpc runs the real `spc selective apply` on its
// compiled monorepo fixture when SPC_BIN and SPC_FIXTURE are set.
func TestSelectionAcceptedBySpc(t *testing.T) {
	bin, fixture := os.Getenv("SPC_BIN"), os.Getenv("SPC_FIXTURE")
	if bin == "" || fixture == "" {
		t.Skip("set SPC_BIN and SPC_FIXTURE to run against spc selective apply")
	}
	cfg := loadSampleConfig(t)
	cfg.Targets = cfg.Targets[:2] // guard is not in the monorepo pipeline
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	p, perr := ParsePipeline(data)
	if perr != nil {
		t.Fatal(perr)
	}
	rules, _ := ExpandProfiles(cfg, []string{"lint", "checks"})
	cases := map[string][]Pick{
		"selected":  {{Target: cfg.TargetByID("ppl"), Tests: []string{"test/ppls/model/ppls_queries_test.exs:42", "test/ppl_blocks"}}, {Target: cfg.TargetByID("front"), Tests: []string{"test/front/models/user_test.exs"}}},
		"whole job": {{Target: cfg.TargetByID("ppl"), Whole: true}},
		"coarsened": {{Target: cfg.TargetByID("front"), Tests: manyTests("test/front", 900)}},
	}
	for name, picks := range cases {
		t.Run(name, func(t *testing.T) {
			plan, berr := BuildPlan(cfg, p, picks, rules)
			if berr != nil {
				t.Fatal(berr)
			}
			out := filepath.Join(t.TempDir(), "out.yml")
			cmd := exec.Command(bin, "selective", "apply", "--input", fixture, "--output", out, "--selection", string(plan.Encoded))
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("spc rejected %s:\n%s", plan.Encoded, b)
			}
		})
	}
}

func TestStatusBeforeThePipelineExists(t *testing.T) {
	_, api, clock, r := setup(t)
	api.workflows["wf-new"] = WorkflowInfo{ID: "wf-new", ProjectID: "proj-1"}
	res, err := r.Status("wf-new", 20*time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusQueued || clock.slept != 20*time.Second {
		t.Errorf("status = %s after %s; it must wait, not spin", res.Status, clock.slept)
	}
}
