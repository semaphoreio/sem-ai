package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/config"
	"github.com/semaphoreio/sem-ai/pkg/output"
	"github.com/semaphoreio/sem-ai/pkg/testrun"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Wait defaults, in seconds. The contract (§3.1) sets 100 s because Claude
// Code's Bash tool times out at 2 minutes. Over MCP every sem-ai tool call
// holds one server-wide lock (executeMu), so a long wait would stall every
// other sem-ai tool: test_run returns as soon as the run is scheduled and
// test_status waits at most 30 s per call (contract §12, open question).
const (
	cliRunWait    = 100
	cliStatusWait = 100
	maxWait       = 600
	mcpRunWait    = 0
	mcpStatusWait = 30
	mcpMaxWait    = 30
)

// errResultPrinted tells Execute that the command already printed its
// result or contract error and set cmdExitCode, so nothing else is printed.
var errResultPrinted = errors.New("result printed")

// cmdExitCode is the process exit code a command asks for (test run, status,
// targets: contract §4.2). Like statusExitCode, only Execute reads it, so the
// MCP server never exits because of it.
var cmdExitCode int

// Tool descriptions from the agent contract §8, with the sem-ai plugin's
// tool names (test_status, not tests_status) and its `wait` parameter.
const (
	testRunDescription = `Run specific tests in Semaphore CI against a pushed commit and get the failures back.

Runs only the CI jobs needed for the tests you pass, plus their setup blocks (image builds,
services), in the project's real CI environment. Usually much faster and cheaper than a full
workflow.

Use it when:
- the tests need services or setup that aren't available locally (databases, Docker images,
  other services), or you want CI's verdict on a few tests before marking a PR ready.
Don't use it when:
- the test runs locally in seconds: run it locally.
- your changes aren't committed and pushed: push first, or use testbox_run for uncommitted code.
- you need the full suite: it runs when the PR is marked ready for review.

tests: test files, directories, globs or file:line. Paths may be repo-relative or relative to a
service directory. Source files are accepted and mapped to the tests that cover them. Omit
tests to run what the branch changed.

Returns outcome (passed, tests_failed, job_failed, no_tests_ran, platform_error, canceled), the
failing tests with file, line and message, and ` + "`next`" + ` with the exact follow-up call. If the run
is still going after wait seconds, call test_status with run_id.`

	testStatusDescription = `Get the status or final result of a test run started with test_run. Waits up to wait seconds
for it to finish. Returns the same result shape as test_run.`

	testTargetsDescription = `List what test_run can run in this project: test targets (which paths they accept, which CI
job runs them) and optional check profiles such as lint. Use it when test_run reports
unmatched paths, or to find the right path format.`
)

const testRunCLINotes = `

CLI:
  The project, branch and commit come from git (origin remote, current branch, HEAD).
  Inputs are resolved against the commit's tree: relative to the current directory
  first, then the repo root, then each target's strip_prefix. The selection is read
  from .semaphore/selective.yml at the commit (--config FILE tries a local draft).

  Output is text unless --json (or --format) is given. Exit codes: 0 passed ·
  1 your code failed (tests_failed, job_failed, no_tests_ran) · 2 bad call, nothing
  scheduled (read error.fix) · 3 not your code (platform_error, canceled, API
  unavailable) · 4 still running after --wait (run the test status command printed
  under Next).

  --wait defaults to 100 s on the CLI. Over MCP, test_run returns once the run is
  scheduled (wait 0) and test_status waits at most 30 s per call, because every
  sem-ai MCP tool call holds one server-wide lock.`

var (
	trTests      []string
	trInclude    []string
	trChanged    bool
	trProject    string
	trBranch     string
	trCommit     string
	trWait       int
	trDryRun     bool
	trForceNew   bool
	trPush       bool
	trJSON       bool
	trConfigFile string

	tsWait  int
	tsRunID string
	tsJSON  bool

	ttCommit     string
	ttConfigFile string
	ttJSON       bool
)

var testRunCmd = &cobra.Command{
	Use:         "run [TESTS...]",
	Short:       "Run specific tests in Semaphore CI against a pushed commit and get the failures back",
	Long:        testRunDescription + testRunCLINotes,
	Annotations: map[string]string{mcpDescriptionAnnotation: testRunDescription},
	Example: `  sem-ai test run plumber/ppl/test/ppls/ppls_test.exs
  sem-ai test run test/ppl/foo_test.exs:42            # service-relative, one test
  sem-ai test run 'front/test/**/*_live_test.exs' --include lint
  sem-ai test run                                     # what the branch changed
  sem-ai test run plumber/ppl/test/ppls/ --dry-run    # show the plan and request, send nothing`,
	Args: cobra.ArbitraryArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmdExitCode = 0
		mcp := invocationSource == "semai-mcp"
		jsonOut := wantJSON(cmd, trJSON)

		wait := trWait
		var waitWarning string
		if !cmd.Flags().Changed("wait") {
			wait = cliRunWait
			if mcp {
				wait = mcpRunWait
			}
		}
		wait, waitWarning = clampWait(wait, mcp)

		opts := testrun.RunOptions{
			Tests:         append(append([]string{}, args...), trTests...),
			Include:       splitList(trInclude),
			Project:       trProject,
			Branch:        trBranch,
			Commit:        trCommit,
			Wait:          time.Duration(wait) * time.Second,
			DryRun:        trDryRun,
			ForceNew:      trForceNew,
			Push:          trPush,
			ConfigFile:    trConfigFile,
			StatusWaitCLI: cliStatusWait,
		}
		if cmd.Flags().Changed("changed") {
			opts.Changed = &trChanged
		}

		r := newTestRunner(!trDryRun || config.IsConfigured())
		if !trDryRun && !config.IsConfigured() {
			return printTestError(cmd, jsonOut, notConfigured())
		}
		res, terr := r.Run(opts)
		if terr != nil {
			return printTestError(cmd, jsonOut, terr)
		}
		if waitWarning != "" {
			res.Warnings = append(res.Warnings, waitWarning)
		}
		return printTestResult(cmd, jsonOut, res)
	},
}

var testStatusCmd = &cobra.Command{
	Use:         "status <run_id>",
	Short:       "Get the status or final result of a test run started with test run",
	Long:        testStatusDescription + "\n\nCLI: --wait defaults to 100 s (max 600). Over MCP it defaults to 30 s and is capped at 30 s. Exit codes as for `test run`.",
	Annotations: map[string]string{mcpDescriptionAnnotation: testStatusDescription},
	Example: `  sem-ai test status 7b1c2e4f-0000-4000-8000-000000000000
  sem-ai test status 7b1c2e4f-0000-4000-8000-000000000000 --wait 0 --json`,
	Args: cobra.ArbitraryArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmdExitCode = 0
		mcp := invocationSource == "semai-mcp"
		jsonOut := wantJSON(cmd, tsJSON)
		if !config.IsConfigured() {
			return printTestError(cmd, jsonOut, notConfigured())
		}

		runID := strings.TrimSpace(tsRunID)
		if f := strings.Fields(strings.Join(args, " ")); runID == "" && len(f) > 0 {
			runID = f[0]
		}
		if runID == "" {
			return printTestError(cmd, jsonOut, testrun.RunNotFound(""))
		}

		wait := tsWait
		if !cmd.Flags().Changed("wait") {
			wait = cliStatusWait
			if mcp {
				wait = mcpStatusWait
			}
		}
		wait, waitWarning := clampWait(wait, mcp)

		r := newTestRunner(true)
		res, terr := r.Status(runID, time.Duration(wait)*time.Second, cliStatusWait)
		if terr != nil {
			return printTestError(cmd, jsonOut, terr)
		}
		if waitWarning != "" {
			res.Warnings = append(res.Warnings, waitWarning)
		}
		return printTestResult(cmd, jsonOut, res)
	},
}

var testTargetsCmd = &cobra.Command{
	Use:         "targets",
	Short:       "List what test run can run in this project: test targets and check profiles",
	Long:        testTargetsDescription + "\n\nCLI: reads .semaphore/selective.yml at HEAD (or --commit); --config FILE reads a local draft instead.",
	Annotations: map[string]string{mcpDescriptionAnnotation: testTargetsDescription},
	Example: `  sem-ai test targets
  sem-ai test targets --config /tmp/selective.yml --json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmdExitCode = 0
		jsonOut := wantJSON(cmd, ttJSON)
		r := newTestRunner(false)
		res, terr := r.Targets(ttConfigFile, ttCommit)
		if terr != nil {
			return printTestError(cmd, jsonOut, terr)
		}
		if jsonOut {
			output.Result(res)
		} else {
			testrun.RenderTargetsText(cmd.OutOrStdout(), res)
		}
		return nil
	},
}

// testRunClock and testRunPollInterval are seams for tests.
var (
	testRunClock        testrun.Clock = testrun.RealClock{}
	testRunPollInterval               = 10 * time.Second
)

// newTestRunner wires the runner to git in the current directory, the API
// and the local run cache.
func newTestRunner(withAPI bool) *testrun.Runner {
	cwd, _ := os.Getwd()
	r := &testrun.Runner{Clock: testRunClock, Cwd: cwd, PollInterval: testRunPollInterval}
	g := testrun.ExecGit{Dir: cwd}
	if _, err := g.RepoRoot(); err == nil {
		r.Git = g
		if dir, err := g.CommonDir(); err == nil {
			r.Cache = testrun.LoadCache(testrun.CachePath(dir))
		}
	}
	if withAPI {
		r.API = newSemAPI()
	} else {
		r.API = offlineAPI{}
	}
	return r
}

func notConfigured() *testrun.Error {
	return &testrun.Error{
		Code:    testrun.CodeNotAuthorized,
		Message: "sem-ai has no Semaphore credentials.",
		Fix:     "Run `sem-ai connect` (or `sem-ai signin`) once, then rerun the same command. `--dry-run` works without credentials.",
		Retry:   testrun.RetryAfterFix,
	}
}

// wantJSON reports whether to print the contract JSON instead of text:
// --json, or an explicit --format json/yaml/compact (the MCP server always
// passes --format json). --format table means the text form.
func wantJSON(cmd *cobra.Command, jsonFlag bool) bool {
	return jsonFlag || (cmd.Flags().Changed("format") && output.GetFormat() != "table")
}

// clampWait keeps a wait within the surface's maximum and says so when it
// had to.
func clampWait(wait int, mcp bool) (int, string) {
	limit := maxWait
	if mcp {
		limit = mcpMaxWait
	}
	switch {
	case wait < 0:
		return 0, ""
	case wait > limit:
		why := ""
		if mcp {
			why = ": each sem-ai MCP tool call holds the server, so waits are short; call test_status again for more"
		}
		return limit, fmt.Sprintf("wait capped at %d s%s", limit, why)
	}
	return wait, ""
}

// splitList splits comma- or space-separated values of a repeatable flag.
func splitList(vals []string) []string {
	var out []string
	for _, v := range vals {
		out = append(out, strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })...)
	}
	return out
}

func printTestResult(cmd *cobra.Command, jsonOut bool, res *testrun.RunResult) error {
	if jsonOut {
		output.Result(res)
	} else {
		testrun.RenderText(cmd.OutOrStdout(), res)
	}
	cmdExitCode = testrun.ExitCode(res)
	return nil
}

// printTestError prints a contract error on stdout (JSON or text) and
// returns errResultPrinted, so the MCP surface marks the call as failed and
// the CLI exits with the error's code without printing it again.
func printTestError(cmd *cobra.Command, jsonOut bool, e *testrun.Error) error {
	if jsonOut {
		output.Result(e.Result())
	} else {
		testrun.RenderErrorText(cmd.OutOrStdout(), e)
	}
	cmdExitCode = e.ExitCode()
	return errResultPrinted
}

// offlineAPI stands in for the API where no call is needed (test targets)
// or possible (a dry run without credentials). Project lookups fail with a
// clear error that a dry run reports as a warning.
type offlineAPI struct{ testrun.API }

func (offlineAPI) ResolveProject(string) (testrun.Project, *testrun.Error) {
	return testrun.Project{}, notConfigured()
}

func (offlineAPI) ProjectsForRemote(string) ([]testrun.Project, []string, *testrun.Error) {
	return nil, nil, notConfigured()
}

func (offlineAPI) WorkflowURL(id string) string { return "" }
func (offlineAPI) JobURL(id string) string      { return "" }

func init() {
	f := testRunCmd.Flags()
	f.StringArrayVar(&trTests, "tests", nil, "test file, directory, glob or file:line (repeatable; same as positional TESTS)")
	f.BoolVar(&trChanged, "changed", false, "also run tests affected by the branch's changes (default: on when no tests are given)")
	f.StringArrayVar(&trInclude, "include", nil, "extra checks by profile name from selective.yml, e.g. lint (repeatable)")
	f.StringVar(&trProject, "project", "", "project name or ID (default: detected from the git remote)")
	f.StringVar(&trBranch, "branch", "", "branch to run on (default: the current branch)")
	f.StringVar(&trCommit, "commit", "", "commit to test (default: HEAD); must be pushed")
	f.IntVar(&trWait, "wait", 0, "seconds to wait for the result before returning; CLI default 100 (max 600), MCP default 0 = return once scheduled (max 30)")
	f.BoolVar(&trDryRun, "dry-run", false, "resolve and validate, print the plan and the exact API request, schedule nothing")
	f.BoolVar(&trForceNew, "force-new", false, "start a new run even if an identical one is running or finished in the last 24 h")
	f.BoolVar(&trPush, "push", false, "push HEAD to origin/<branch> first if it isn't pushed")
	f.BoolVar(&trJSON, "json", false, "print the result as JSON (RunResult)")
	f.StringVar(&trConfigFile, "config", "", "read selective.yml from this local file instead of .semaphore/selective.yml at the commit (to try a draft)")
	// --test is the natural singular; normalize it to --tests.
	f.SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "test" {
			name = "tests"
		}
		return pflag.NormalizedName(name)
	})

	sf := testStatusCmd.Flags()
	sf.IntVar(&tsWait, "wait", 0, "seconds to wait for the run to finish; CLI default 100 (max 600), MCP default 30 (max 30)")
	sf.StringVar(&tsRunID, "run-id", "", "run id returned by test run (same as the positional argument)")
	sf.BoolVar(&tsJSON, "json", false, "print the result as JSON (RunResult)")

	tf := testTargetsCmd.Flags()
	tf.StringVar(&ttCommit, "commit", "", "read the config at this commit (default: HEAD)")
	tf.StringVar(&ttConfigFile, "config", "", "read selective.yml from this local file instead of the commit")
	tf.BoolVar(&ttJSON, "json", false, "print the result as JSON (TargetsResult)")

	testCmd.AddCommand(testRunCmd)
	testCmd.AddCommand(testStatusCmd)
	testCmd.AddCommand(testTargetsCmd)
}
