// Package testrun implements selective test runs: `sem-ai test run`,
// `test status` and `test targets`.
//
// The agent-facing behavior (inputs, results, outcomes, errors) follows the
// selective test runs agent contract, draft v1. The selection sent to CI is the
// contract's Appendix A wire format, SEM_SELECTION v1, which `spc selective
// apply` turns into a narrowed pipeline in the project's pre-flight check.
//
// In Phase 1 the client resolves everything: test paths, profiles and
// strip_prefix. The pipeline-side transform only applies what it is given.
package testrun

// ContractVersion is the agent contract version every result carries.
const ContractVersion = "1"

// Run statuses.
const (
	StatusQueued  = "queued"
	StatusRunning = "running"
	StatusDone    = "done"
)

// Outcomes, set when status is "done" (contract §4.1).
const (
	OutcomePassed        = "passed"
	OutcomeTestsFailed   = "tests_failed"
	OutcomeJobFailed     = "job_failed"
	OutcomeNoTestsRan    = "no_tests_ran"
	OutcomePlatformError = "platform_error"
	OutcomeCanceled      = "canceled"
)

// Input resolutions (contract §3.2).
const (
	ResMatched          = "matched"
	ResExpanded         = "expanded"
	ResDowngraded       = "downgraded"
	ResMappedFromSource = "mapped_from_source"
	ResAmbiguous        = "ambiguous"
	ResUnmatched        = "unmatched"
	ResNotInCommit      = "not_in_commit"
	ResUnsupported      = "unsupported"
	ResRejected         = "rejected"
)

// Plan target modes, shared with SEM_SELECTION v1.
const (
	ModeSelected = "selected"
	ModeWholeJob = "whole_job"
)

// CLI exit codes (contract §4.2).
const (
	ExitPassed       = 0
	ExitCodeFailed   = 1
	ExitBadCall      = 2
	ExitNotYourCode  = 3
	ExitStillRunning = 4
)

// RunResult is what `test run` and `test status` return (contract §4).
type RunResult struct {
	ContractVersion string            `json:"contract_version"`
	RunID           string            `json:"run_id"`
	URL             string            `json:"url"`
	Status          string            `json:"status"`
	Outcome         string            `json:"outcome,omitempty"`
	Reused          bool              `json:"reused,omitempty"`
	Superseded      []string          `json:"superseded,omitempty"`
	Commit          Commit            `json:"commit"`
	Plan            []PlanTarget      `json:"plan"`
	Inputs          []InputResolution `json:"inputs"`
	Counts          *Counts           `json:"counts,omitempty"`
	Failures        []TestFailure     `json:"failures,omitempty"`
	FailedJobs      []FailedJob       `json:"failed_jobs,omitempty"`
	Timing          Timing            `json:"timing"`
	Warnings        []string          `json:"warnings"`
	Next            []NextStep        `json:"next"`

	// DryRun is set only by `test run --dry-run`: the run was resolved and
	// validated but not scheduled, and RunID and URL are empty. Additive to
	// the contract.
	DryRun *DryRun `json:"dry_run,omitempty"`
}

// Commit identifies what a run tests.
type Commit struct {
	Project string `json:"project"`
	Branch  string `json:"branch"`
	SHA     string `json:"sha"`
}

// Counts summarizes the JUnit reports of a finished run.
type Counts struct {
	SelectedFiles int `json:"selected_files"`
	ExecutedTests int `json:"executed_tests"`
	Passed        int `json:"passed"`
	Failed        int `json:"failed"`
	Skipped       int `json:"skipped"`
}

// Timing of a run. typical_full_run_s is Phase 3 and never set here.
type Timing struct {
	QueuedS         *int `json:"queued_s,omitempty"`
	ElapsedS        int  `json:"elapsed_s"`
	TypicalFullRunS *int `json:"typical_full_run_s,omitempty"`
}

// PlanTarget is one job the run executes.
type PlanTarget struct {
	Target      string   `json:"target"`
	Block       string   `json:"block"`
	Job         string   `json:"job"`
	Mode        string   `json:"mode"`
	Tests       []string `json:"tests"`
	SetupBlocks []string `json:"setup_blocks"`
	// Note says why the target runs the way it does, e.g. "coarsened: list
	// over budget". Additive to the contract.
	Note string `json:"note,omitempty"`
}

// InputResolution records what happened to one input (contract §3.2).
type InputResolution struct {
	Input       string   `json:"input"`
	Resolution  string   `json:"resolution"`
	Resolved    []string `json:"resolved"`
	Target      string   `json:"target,omitempty"`
	Note        string   `json:"note,omitempty"`
	Suggestions []string `json:"suggestions,omitempty"`
}

// Runs reports whether the input contributes anything to the run.
func (r InputResolution) Runs() bool {
	switch r.Resolution {
	case ResMatched, ResExpanded, ResDowngraded, ResMappedFromSource:
		return true
	}
	return false
}

// TestFailure is one failed test case from the JUnit reports.
type TestFailure struct {
	Test    string `json:"test"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
	Excerpt string `json:"excerpt"`
	Target  string `json:"target"`
	JobURL  string `json:"job_url"`
}

// FailedJob is a job that did not pass.
type FailedJob struct {
	Block          string `json:"block"`
	Job            string `json:"job"`
	FailedCommand  string `json:"failed_command,omitempty"`
	ExitCode       *int   `json:"exit_code,omitempty"`
	PlatformReason string `json:"platform_reason,omitempty"`
	Excerpt        string `json:"excerpt"`
	JobURL         string `json:"job_url"`
}

// NextStep is a follow-up call. The first entry of `next` is the recommended one.
type NextStep struct {
	Why string   `json:"why"`
	CLI string   `json:"cli,omitempty"`
	MCP *MCPCall `json:"mcp,omitempty"`
}

// MCPCall is the same follow-up as an MCP tool call on the sem-ai plugin server.
type MCPCall struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args"`
}

// DryRun describes what `test run` would send, without sending it.
type DryRun struct {
	// Request is the exact body of POST /api/v1alpha/plumber-workflows.
	Request CreateRequest `json:"request"`
	// Endpoint is the API path the request would go to.
	Endpoint string `json:"endpoint"`
	// SelectionBytes is the size of SEM_SELECTION against its 32 KiB budget.
	SelectionBytes int `json:"selection_bytes"`
	// IdempotencyKey is the reuse key (contract §3.5).
	IdempotencyKey string `json:"idempotency_key"`
	// WouldReuse is the cached run a real call would check for reuse first.
	WouldReuse string `json:"would_reuse,omitempty"`
	// WouldPush is set when --push would push HEAD before scheduling.
	WouldPush string `json:"would_push,omitempty"`
}

// CreateRequest is the body of POST /api/v1alpha/plumber-workflows.
type CreateRequest struct {
	ProjectID    string            `json:"project_id"`
	Reference    string            `json:"reference"`
	CommitSHA    string            `json:"commit_sha"`
	PipelineFile string            `json:"pipeline_file"`
	Parameters   map[string]string `json:"parameters"`
}

// TargetsResult is what `test targets` returns (contract §6).
type TargetsResult struct {
	ContractVersion string        `json:"contract_version"`
	ConfigSource    string        `json:"config_source"`
	Targets         []TargetInfo  `json:"targets"`
	Profiles        []ProfileInfo `json:"profiles"`
	Next            []NextStep    `json:"next"`
	// Additive: where the config was read from, and any problems with it.
	ConfigPath string   `json:"config_path,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// TargetInfo describes one target for `test targets`.
type TargetInfo struct {
	ID           string   `json:"id"`
	Block        string   `json:"block"`
	Job          string   `json:"job"`
	Match        []string `json:"match"`
	Sources      []string `json:"sources"`
	SupportsLine bool     `json:"supports_line"`
	AcceptsDirs  bool     `json:"accepts_dirs"`
	Example      string   `json:"example"`
	// Additive: how the job receives the list.
	StripPrefix string `json:"strip_prefix,omitempty"`
	Env         string `json:"env,omitempty"`
	Format      string `json:"format,omitempty"`
}

// ProfileInfo describes one include profile. Jobs are the "Block / Job"
// names the profile matches in the pipeline (capped at 30), or its entries
// when the pipeline can't be read.
type ProfileInfo struct {
	Name string   `json:"name"`
	Jobs []string `json:"jobs"`
	// Patterns are the profile's entries as written, and JobCount the number
	// of jobs they match before Jobs is capped. Additive.
	Patterns []string `json:"patterns,omitempty"`
	JobCount int      `json:"job_count,omitempty"`
}

// ErrorResult is returned when nothing was scheduled (contract §7).
type ErrorResult struct {
	ContractVersion string `json:"contract_version"`
	Error           *Error `json:"error"`
}

// Retry values for errors.
const (
	RetryAfterFix = "after_fix"
	RetrySameCall = "same_call"
	RetryNo       = "no"
)

// Error is a contract error. It implements error so it can travel through
// ordinary Go error returns.
type Error struct {
	Code         string         `json:"code"`
	Message      string         `json:"message"`
	Fix          string         `json:"fix"`
	Retry        string         `json:"retry"`
	Details      map[string]any `json:"details,omitempty"`
	Alternatives []NextStep     `json:"alternatives,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// ExitCode is the CLI exit code for the error: 3 for transient platform
// problems, 2 for everything else (contract §7).
func (e *Error) ExitCode() int {
	switch e.Code {
	case CodeRateLimited, CodePlatformUnavailable:
		return ExitNotYourCode
	}
	return ExitBadCall
}

// Result wraps the error in the contract envelope.
func (e *Error) Result() ErrorResult {
	return ErrorResult{ContractVersion: ContractVersion, Error: e}
}

// Error codes (contract §7). Additions: BRANCH_NOT_DETECTED (detached HEAD,
// no single remote branch contains the commit) and REQUEST_REJECTED (the API
// refused the create request for a reason none of the others covers).
// COMMIT_NOT_FOUND is a Phase 2 code reused for a --commit that isn't local.
const (
	CodeNotInGitRepo        = "NOT_IN_GIT_REPO"
	CodeProjectNotFound     = "PROJECT_NOT_FOUND"
	CodeProjectAmbiguous    = "PROJECT_AMBIGUOUS"
	CodeNotAuthorized       = "NOT_AUTHORIZED"
	CodeUncommittedChanges  = "UNCOMMITTED_CHANGES"
	CodeHeadNotPushed       = "HEAD_NOT_PUSHED"
	CodeBranchNotDetected   = "BRANCH_NOT_DETECTED"
	CodeCommitNotFound      = "COMMIT_NOT_FOUND"
	CodeRequestRejected     = "REQUEST_REJECTED"
	CodeNoConfig            = "NO_CONFIG"
	CodeConfigInvalid       = "CONFIG_INVALID"
	CodeTargetNotInPipeline = "TARGET_NOT_IN_PIPELINE"
	CodeNoTestsMatched      = "NO_TESTS_MATCHED"
	CodeNothingToRun        = "NOTHING_TO_RUN"
	CodeSelectionTooLarge   = "SELECTION_TOO_LARGE"
	CodeRateLimited         = "RATE_LIMITED"
	CodePlatformUnavailable = "PLATFORM_UNAVAILABLE"
	CodeRunNotFound         = "RUN_NOT_FOUND"
)
