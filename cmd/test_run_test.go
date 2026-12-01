package cmd

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/config"
	"github.com/semaphoreio/sem-ai/pkg/testrun"
	"github.com/spf13/cobra"
)

// sampleSelectiveYML is a small selective.yml for the cmd-level tests.
const sampleSelectiveYML = `version: v1
targets:
  - id: ppl
    block: "Ppl: QA"
    job: "Test"
    match: ["plumber/ppl/test/**/*_test.exs"]
    sources: ["plumber/ppl/lib/**"]
    strip_prefix: "plumber/ppl/"
    env: TEST_FILE
    supports_line: true
    accepts_dirs: true
profiles:
  lint: ["*: QA/Credo"]
`

const samplePipelineYML = `version: v1.0
name: Semaphore
blocks:
  - name: "Ppl: Provision Test Image"
    dependencies: []
    task: {jobs: [{name: Build test image, commands: [make build]}]}
  - name: "Ppl: QA"
    dependencies: ["Ppl: Provision Test Image"]
    task:
      jobs:
        - {name: Credo, commands: [make lint.ex]}
        - {name: Test, commands: [make test.ex], parallelism: 2}
`

type fakeTestClock struct{ now time.Time }

func (c *fakeTestClock) Now() time.Time        { return c.now }
func (c *fakeTestClock) Sleep(d time.Duration) { c.now = c.now.Add(d) }

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// pushedCheckout creates a repo whose feature-x branch is pushed to a local
// bare origin, and chdirs into it.
func pushedCheckout(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base := t.TempDir()
	origin, dir := filepath.Join(base, "origin.git"), filepath.Join(base, "work")
	gitIn(t, base, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, base, "init", "-q", "-b", "feature-x", dir)
	for p, c := range map[string]string{
		".semaphore/semaphore.yml":               samplePipelineYML,
		".semaphore/selective.yml":               sampleSelectiveYML,
		"plumber/ppl/test/actions_test.exs":      "# test\n",
		"plumber/ppl/test/ppl_blocks/a_test.exs": "# test\n",
		"plumber/ppl/lib/ppl/actions.ex":         "# src\n",
	} {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "remote", "add", "origin", origin)
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "init")
	gitIn(t, dir, "push", "-q", "-u", "origin", "feature-x")
	t.Chdir(dir)
	return dir
}

// noCredentials points sem-ai at an empty home so the developer's own
// ~/.sem.yaml is never read.
func noCredentials(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(config.EnvToken, "")
	t.Setenv(config.EnvHost, "")
	t.Setenv(config.EnvContext, "")
}

func asMCP(t *testing.T) {
	t.Helper()
	prev := invocationSource
	invocationSource = "semai-mcp"
	t.Cleanup(func() { invocationSource = prev })
}

func findLeaf(t *testing.T, name string) *cobra.Command {
	t.Helper()
	var found *cobra.Command
	eachToolLeaf(rootCmd, "", func(c *cobra.Command, tool string) {
		if tool == name {
			found = c
		}
	})
	if found == nil {
		t.Fatalf("no MCP tool %s", name)
	}
	return found
}

func TestTestRunMCPTools(t *testing.T) {
	cases := map[string]string{
		"test_run":     testRunDescription,
		"test_status":  testStatusDescription,
		"test_targets": testTargetsDescription,
	}
	for name, desc := range cases {
		leaf := findLeaf(t, name)
		tool := buildMCPTool(leaf, name)
		if tool.Description != desc {
			t.Errorf("%s description = %q, want the contract §8 text", name, tool.Description)
		}
		if strings.Contains(tool.Description, "tests_status") || strings.Contains(tool.Description, "wait_seconds") {
			t.Errorf("%s uses remote-MCP names: %q", name, tool.Description)
		}
	}
	if !strings.HasPrefix(testRunCmd.Short, "Run specific tests in Semaphore CI") || strings.Contains(testRunCmd.Short, "\n") {
		t.Errorf("Short must be the first line of the description: %q", testRunCmd.Short)
	}

	tool := buildMCPTool(findLeaf(t, "test_run"), "test_run")
	props := tool.InputSchema.Properties
	for name, typ := range map[string]string{"args": "string", "tests": "array", "include": "array", "wait": "number", "dry-run": "boolean", "force-new": "boolean", "changed": "boolean", "project": "string", "config": "string"} {
		p, ok := props[name].(map[string]any)
		if !ok {
			t.Errorf("test_run schema has no %q", name)
			continue
		}
		if p["type"] != typ {
			t.Errorf("test_run %q type = %v, want %s", name, p["type"], typ)
		}
	}
	if d := props["wait"].(map[string]any)["description"].(string); strings.Contains(d, "(default:") {
		t.Errorf("wait must not advertise one default for both surfaces: %q", d)
	}
	st := buildMCPTool(findLeaf(t, "test_status"), "test_status")
	if _, ok := st.InputSchema.Properties["run-id"]; !ok {
		t.Error("test_status has a named run-id parameter")
	}
}

func TestTestRunSingularTestFlag(t *testing.T) {
	f := testRunCmd.Flags().Lookup("test")
	if f == nil || f.Name != "tests" {
		t.Errorf("--test is an alias of --tests, got %+v", f)
	}
}

// TestTestRunMCPDryRun drives test_run the way the MCP server does: one
// whitespace-separated "args" string plus a tests array.
func TestTestRunMCPDryRun(t *testing.T) {
	noCredentials(t)
	pushedCheckout(t)
	asMCP(t)

	args := toolCLIArgs(testRunCmd, map[string]any{
		"args":    "plumber/ppl/test/actions_test.exs test/ppl_blocks/",
		"tests":   []any{"plumber/ppl/test/actions_test.exs:3"},
		"include": []any{"lint"},
		"dry-run": true,
		"project": "semaphore",
	})
	out, err := executeCobra(args)
	if err != nil {
		t.Fatalf("test_run: %v\n%s", err, out)
	}
	var res testrun.RunResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("MCP output must be the RunResult JSON: %v\n%s", err, out)
	}
	if res.DryRun == nil || res.Status != "dry_run" {
		t.Fatalf("res = %+v", res)
	}
	sel := res.DryRun.Request.Parameters["SEM_SELECTION"]
	want := `{"v":1,"targets":[{"block":"Ppl: QA","job":"Test","mode":"selected","tests":["test/actions_test.exs","test/ppl_blocks","test/actions_test.exs:3"],"env":"TEST_FILE"}],"include":[{"block":"*: QA","job":"Credo"}]}`
	// test/actions_test.exs:3 is dropped: the whole file is already selected.
	want = strings.Replace(want, `,"test/actions_test.exs:3"`, "", 1)
	if sel != want {
		t.Errorf("SEM_SELECTION =\n%s\nwant\n%s", sel, want)
	}
	if len(res.Inputs) != 3 {
		t.Errorf("the args string must be split into inputs: %+v", res.Inputs)
	}
	if res.DryRun.Request.ProjectID != "UNRESOLVED" || res.Commit.Project != "semaphore" || res.DryRun.Request.Reference != "refs/heads/feature-x" {
		t.Errorf("request = %+v", res.DryRun.Request)
	}
	if next := res.Next[0].MCP; next == nil || next.Tool != "test_run" {
		t.Errorf("next = %+v", res.Next)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "a real run would stop here: NOT_AUTHORIZED") {
		t.Errorf("without credentials the project is reported as unresolved: %q", res.Warnings)
	}
}

func TestTestRunCLITextAndExitCodes(t *testing.T) {
	noCredentials(t)
	t.Chdir(t.TempDir()) // not a git repo

	out, err := executeCobra([]string{"test", "run", "--dry-run", "x_test.exs"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if cmdExitCode != testrun.ExitBadCall {
		t.Errorf("exit code = %d, want 2", cmdExitCode)
	}
	if !strings.HasPrefix(out, "ERROR  NOT_IN_GIT_REPO: ") || !strings.Contains(out, "\nNext:\n") {
		t.Errorf("text error:\n%s", out)
	}

	out, _ = executeCobra([]string{"test", "run", "--dry-run", "--json", "x_test.exs"})
	var er testrun.ErrorResult
	if err := json.Unmarshal([]byte(out), &er); err != nil || er.Error.Code != testrun.CodeNotInGitRepo || er.ContractVersion != "1" {
		t.Errorf("--json error = %s", out)
	}

	// Without credentials, a real run says how to connect.
	pushedCheckout(t)
	out, _ = executeCobra([]string{"test", "run", "plumber/ppl/test/actions_test.exs"})
	if !strings.Contains(out, "sem-ai connect") || cmdExitCode != testrun.ExitBadCall {
		t.Errorf("exit %d:\n%s", cmdExitCode, out)
	}

	// A dry run prints text by default and exits 0.
	out, err = executeCobra([]string{"test", "run", "--dry-run", "--project", "semaphore", "plumber/ppl/test/actions_test.exs"})
	if err != nil || cmdExitCode != 0 {
		t.Fatalf("exit %d, err %v:\n%s", cmdExitCode, err, out)
	}
	if !strings.HasPrefix(out, "DRY RUN  would run Ppl: QA / Test (1 selected entry)") || !strings.Contains(out, "Request (not sent): POST /api/v1alpha/plumber-workflows") {
		t.Errorf("text:\n%s", out)
	}

	out, err = executeCobra([]string{"test", "targets"})
	if err != nil || !strings.HasPrefix(out, "TARGETS  1 targets, 1 profiles") || !strings.Contains(out, "example: sem-ai test run plumber/ppl/test/actions_test.exs") {
		t.Errorf("targets (err %v):\n%s", err, out)
	}
}

func TestClampWait(t *testing.T) {
	cases := []struct {
		wait, want int
		mcp, warn  bool
	}{
		{100, 100, false, false},
		{900, 600, false, true},
		{100, 30, true, true},
		{10, 10, true, false},
		{-5, 0, false, false},
	}
	for _, tc := range cases {
		got, w := clampWait(tc.wait, tc.mcp)
		if got != tc.want || (w != "") != tc.warn {
			t.Errorf("clampWait(%d, mcp=%v) = %d, %q", tc.wait, tc.mcp, got, w)
		}
	}
}

// statusAPI serves one finished, passing selective run.
func statusAPI(t *testing.T, state string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1alpha/plumber-workflows/wf-1":
			writeJSON(w, 200, map[string]any{"workflow": map[string]any{"wf_id": "wf-1", "initial_ppl_id": "ppl-1", "project_id": "proj-1", "branch_name": "feature-x", "commit_sha": "abc123", "created_at": map[string]any{"seconds": 1796119200}}})
		case r.URL.Path == "/api/v1alpha/plumber-workflows/nope":
			writeJSON(w, 404, map[string]any{"message": "not found"})
		case r.URL.Path == "/api/v1alpha/pipelines/ppl-1":
			ppl := map[string]any{"ppl_id": "ppl-1", "wf_id": "wf-1", "state": state, "created_at": "2026-12-01 10:00:00.000000Z", "running_at": "2026-12-01 10:00:20.000000Z", "done_at": "2026-12-01 10:02:10.000000Z",
				"env_vars": []map[string]any{{"name": "SEM_SELECTION", "value": `{"v":1,"targets":[{"block":"Ppl: QA","job":"Test","mode":"selected","tests":["test/actions_test.exs"],"env":"TEST_FILE"}]}`}}}
			if state == "done" {
				ppl["result"] = "passed"
			}
			writeJSON(w, 200, map[string]any{"pipeline": ppl, "blocks": []map[string]any{
				{"name": "Ppl: Provision Test Image", "jobs": []map[string]any{{"name": "Build test image", "job_id": "j-setup", "status": "FINISHED", "result": "PASSED"}}},
				{"name": "Ppl: QA", "jobs": []map[string]any{{"name": "Test", "job_id": "j-test", "status": "FINISHED", "result": "PASSED"}}},
			}})
		case r.URL.Path == "/api/v1alpha/artifacts/signed_url":
			writeJSON(w, 404, map[string]any{"message": "not found"})
		case r.URL.Path == "/api/v1alpha/logs/j-test":
			writeJSON(w, 200, map[string]any{"events": []map[string]any{
				{"event": "cmd_started", "directive": "make test.ex"},
				{"event": "cmd_output", "output": "....\nFinished in 1.2 seconds\n4 tests, 0 failures\n"},
				{"event": "cmd_finished", "directive": "make test.ex", "exit_code": 0},
			}})
		case r.URL.Path == "/api/v1alpha/logs/j-setup":
			t.Errorf("setup-only jobs need no test report")
			writeJSON(w, 404, nil)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			writeJSON(w, 404, nil)
		}
	}
}

func TestTestStatusCLI(t *testing.T) {
	apiMock(t, statusAPI(t, "done"))
	t.Chdir(t.TempDir())

	out, err := executeCobra([]string{"test", "status", "wf-1", "--wait", "0", "--json"})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var res testrun.RunResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if res.Status != "done" || res.Outcome != "passed" || res.Counts.ExecutedTests != 4 || res.Timing.ElapsedS != 130 || *res.Timing.QueuedS != 20 {
		t.Errorf("res = %+v counts %+v timing %+v", res, res.Counts, res.Timing)
	}
	if len(res.Plan) != 1 || res.Plan[0].Block != "Ppl: QA" || res.URL != "https://example.test/workflows/wf-1" {
		t.Errorf("plan = %+v url = %s", res.Plan, res.URL)
	}
	if cmdExitCode != 0 {
		t.Errorf("exit code = %d", cmdExitCode)
	}

	out, _ = executeCobra([]string{"test", "status", " ", "--wait", "0"})
	if !strings.HasPrefix(out, "ERROR  RUN_NOT_FOUND") {
		t.Errorf("a blank run id is RUN_NOT_FOUND:\n%s", out)
	}

	out, _ = executeCobra([]string{"test", "status", "wf-1", "--wait", "0", "--format", "table"})
	if !strings.HasPrefix(out, "PASSED  4 tests passed") {
		t.Errorf("--format table prints the text form:\n%s", out)
	}

	out, _ = executeCobra([]string{"test", "status", "nope", "--wait", "0", "--json"})
	if !strings.Contains(out, `"code": "RUN_NOT_FOUND"`) || cmdExitCode != testrun.ExitBadCall {
		t.Errorf("exit %d:\n%s", cmdExitCode, out)
	}
}

// TestTestStatusMCPWaitIsBounded: over MCP, test_status waits at most 30 s
// by default, so it never holds the server lock for long.
func TestTestStatusMCPWaitIsBounded(t *testing.T) {
	apiMock(t, statusAPI(t, "running"))
	t.Chdir(t.TempDir())
	asMCP(t)
	clock := &fakeTestClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	prevClock := testRunClock
	testRunClock = clock
	t.Cleanup(func() { testRunClock = prevClock })
	start := clock.now

	out, err := executeCobra(toolCLIArgs(testStatusCmd, map[string]any{"args": "wf-1"}))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if waited := clock.now.Sub(start); waited != mcpStatusWait*time.Second {
		t.Errorf("waited %s, want the MCP default %ds", waited, mcpStatusWait)
	}
	var res testrun.RunResult
	_ = json.Unmarshal([]byte(out), &res)
	if res.Status != "running" || res.Next[0].MCP.Tool != "test_status" {
		t.Errorf("res = %+v", res)
	}

	start = clock.now
	out, _ = executeCobra(toolCLIArgs(testStatusCmd, map[string]any{"run-id": "wf-1", "wait": 300}))
	if waited := clock.now.Sub(start); waited != mcpMaxWait*time.Second {
		t.Errorf("waited %s, want the cap %ds", waited, mcpMaxWait)
	}
	if !strings.Contains(out, "wait capped at 30 s") {
		t.Errorf("a capped wait says so: %s", out)
	}
}

func TestParseAPITime(t *testing.T) {
	want := time.Date(2026, 12, 1, 10, 0, 20, 0, time.UTC)
	for _, raw := range []string{`"2026-12-01 10:00:20.000000Z"`, `"2026-12-01T10:00:20Z"`, `{"seconds": 1796119220, "nanos": 0}`, `1796119220`} {
		if got := parseAPITime(json.RawMessage(raw)); !got.Equal(want) {
			t.Errorf("parseAPITime(%s) = %s", raw, got)
		}
	}
	for _, raw := range []string{`"1970-01-01 00:00:00.000000Z"`, `{"seconds": 0}`, `null`, ``} {
		if got := parseAPITime(json.RawMessage(raw)); !got.IsZero() {
			t.Errorf("parseAPITime(%s) = %s, want zero", raw, got)
		}
	}
}

func TestParseJobFailure(t *testing.T) {
	body := `{"events":[
		{"event":"cmd_started","directive":"checkout"},
		{"event":"cmd_output","output":"ok\n"},
		{"event":"cmd_finished","directive":"checkout","exit_code":0},
		{"event":"cmd_started","directive":"make lint.ex"},
		{"event":"cmd_output","output":"lib/a.ex:1: warning\n"},
		{"event":"cmd_output","output":"lib/b.ex:2: error\n"},
		{"event":"cmd_finished","directive":"make lint.ex","exit_code":1},
		{"event":"cmd_started","directive":"cleanup"},
		{"event":"cmd_finished","directive":"cleanup","exit_code":0}
	]}`
	f := parseJobFailure([]byte(body))
	if f.Command != "make lint.ex" || *f.ExitCode != 1 || f.Excerpt != "lib/a.ex:1: warning\nlib/b.ex:2: error" {
		t.Errorf("failure = %+v", f)
	}
}

func TestCreateWorkflowErrors(t *testing.T) {
	cases := []struct {
		status int
		header string
		code   string
	}{
		{404, "", testrun.CodeNotAuthorized},
		{401, "", testrun.CodeNotAuthorized},
		{429, "42", testrun.CodeRateLimited},
		{500, "", testrun.CodePlatformUnavailable},
		{400, "", testrun.CodeRequestRejected},
	}
	for _, tc := range cases {
		reqs, _, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
			if tc.header != "" {
				w.Header().Set("Retry-After", tc.header)
			}
			writeJSON(w, tc.status, map[string]any{"message": "nope"})
		})
		_, _, err := newSemAPI().CreateWorkflow(testrun.CreateRequest{ProjectID: "p", Reference: "refs/heads/x", CommitSHA: "abc", PipelineFile: ".semaphore/semaphore.yml", Parameters: map[string]string{"SEM_SELECTION": `{"v":1}`}})
		if err == nil || err.Code != tc.code {
			t.Errorf("HTTP %d: err = %v, want %s", tc.status, err, tc.code)
			continue
		}
		if tc.status == 429 && err.Details["retry_after_s"] != 42 {
			t.Errorf("retry_after_s = %v", err.Details)
		}
		if n := count(reqs, "POST", "/api/v1alpha/plumber-workflows"); n != 1 {
			t.Errorf("HTTP %d: create sent %d times; it must never be retried", tc.status, n)
		}
	}

	reqs, _, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"workflow_id": "wf-9", "pipeline_id": "ppl-9"})
	})
	wf, ppl, err := newSemAPI().CreateWorkflow(testrun.CreateRequest{ProjectID: "p", Reference: "refs/heads/x", CommitSHA: "abc", PipelineFile: ".semaphore/semaphore.yml", Parameters: map[string]string{"SEM_SELECTION": `{"v":1}`}})
	if err != nil || wf != "wf-9" || ppl != "ppl-9" {
		t.Fatalf("wf=%s ppl=%s err=%v", wf, ppl, err)
	}
	body := find(t, reqs, "POST", "/api/v1alpha/plumber-workflows").Body
	if body["reference"] != "refs/heads/x" || body["commit_sha"] != "abc" || body["parameters"].(map[string]any)["SEM_SELECTION"] != `{"v":1}` {
		t.Errorf("body = %v", body)
	}
}
