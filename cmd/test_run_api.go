package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/client"
	"github.com/semaphoreio/sem-ai/pkg/config"
	"github.com/semaphoreio/sem-ai/pkg/gitutil"
	"github.com/semaphoreio/sem-ai/pkg/testparse"
	"github.com/semaphoreio/sem-ai/pkg/testrun"
)

// semAPI implements testrun.API with the Semaphore public API.
type semAPI struct {
	c    *client.Client
	host string
}

func newSemAPI() *semAPI {
	return &semAPI{c: client.New(), host: config.GetHost()}
}

var _ testrun.API = (*semAPI)(nil)

func platformUnavailable(what string, err error) *testrun.Error {
	return &testrun.Error{
		Code:    testrun.CodePlatformUnavailable,
		Message: fmt.Sprintf("The Semaphore API failed while %s: %v.", what, err),
		Fix:     "Retry the same call in a minute.",
		Retry:   testrun.RetrySameCall,
	}
}

func notAuthorized(status int, permission string) *testrun.Error {
	if status == 401 {
		return &testrun.Error{
			Code:    testrun.CodeNotAuthorized,
			Message: "The API token was rejected (HTTP 401).",
			Fix:     "Run `sem-ai connect` (or `sem-ai signin`) to refresh the credentials, then rerun.",
			Retry:   testrun.RetryNo,
		}
	}
	return &testrun.Error{
		Code:    testrun.CodeNotAuthorized,
		Message: fmt.Sprintf("You don't have permission for this on the project (HTTP %d; the API reports missing permissions as 404).", status),
		Fix:     fmt.Sprintf("Ask a project admin for a role that has %s.", permission),
		Retry:   testrun.RetryNo,
		Details: map[string]any{"permission": permission},
	}
}

type apiProject struct {
	Metadata struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	} `json:"metadata"`
	Spec struct {
		Repository struct {
			URL  string `json:"url"`
			Name string `json:"name"`
		} `json:"repository"`
	} `json:"spec"`
}

func (a *semAPI) listProjects() ([]apiProject, *testrun.Error) {
	items, err := a.c.ListAll("projects", nil)
	if err != nil {
		var se *client.StatusError
		if errors.As(err, &se) && (se.StatusCode == 401 || se.StatusCode == 403) {
			return nil, notAuthorized(se.StatusCode, "project.view")
		}
		return nil, platformUnavailable("listing projects", err)
	}
	out := make([]apiProject, 0, len(items))
	for _, raw := range items {
		var p apiProject
		if json.Unmarshal(raw, &p) == nil && p.Metadata.ID != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

func (a *semAPI) ResolveProject(nameOrID string) (testrun.Project, *testrun.Error) {
	resp, err := a.c.Get("projects", nameOrID)
	if err != nil {
		return testrun.Project{}, platformUnavailable("looking up project "+nameOrID, err)
	}
	if resp.StatusCode == 401 {
		return testrun.Project{}, notAuthorized(401, "")
	}
	if resp.StatusCode == 200 {
		var p apiProject
		if json.Unmarshal(resp.Body, &p) == nil && p.Metadata.ID != "" {
			return testrun.Project{ID: p.Metadata.ID, Name: p.Metadata.Name}, nil
		}
	}
	// The direct GET matches names only; an ID needs the list.
	projects, perr := a.listProjects()
	if perr != nil {
		return testrun.Project{}, perr
	}
	var names []string
	for _, p := range projects {
		if p.Metadata.Name == nameOrID || p.Metadata.ID == nameOrID {
			return testrun.Project{ID: p.Metadata.ID, Name: p.Metadata.Name}, nil
		}
		names = append(names, p.Metadata.Name)
	}
	return testrun.Project{}, &testrun.Error{
		Code:    testrun.CodeProjectNotFound,
		Message: fmt.Sprintf("No project named %q (or with that ID) that you can access.", nameOrID),
		Fix:     "Pass --project with one of the projects listed in details.",
		Retry:   testrun.RetryAfterFix,
		Details: map[string]any{"projects": firstN(names, 30)},
	}
}

func (a *semAPI) ProjectsForRemote(remoteURL string) ([]testrun.Project, []string, *testrun.Error) {
	projects, perr := a.listProjects()
	if perr != nil {
		return nil, nil, perr
	}
	ownerRepo := strings.ToLower(gitutil.RepoOwnerAndName(remoteURL))
	repoName := gitutil.RepoName(remoteURL)
	var byOwnerRepo, byName []testrun.Project
	var names []string
	for _, p := range projects {
		names = append(names, p.Metadata.Name)
		cand := testrun.Project{ID: p.Metadata.ID, Name: p.Metadata.Name}
		switch {
		case ownerRepo != "" && strings.ToLower(gitutil.RepoOwnerAndName(p.Spec.Repository.URL)) == ownerRepo:
			byOwnerRepo = append(byOwnerRepo, cand)
		case repoName != "" && p.Spec.Repository.Name == repoName:
			byName = append(byName, cand)
		}
	}
	if len(byOwnerRepo) > 0 {
		return byOwnerRepo, names, nil
	}
	return byName, names, nil
}

func (a *semAPI) CreateWorkflow(req testrun.CreateRequest) (string, string, *testrun.Error) {
	body, err := json.Marshal(req)
	if err != nil {
		return "", "", platformUnavailable("encoding the request", err)
	}
	// Sent once: the create endpoint has no idempotency key, so a retry after
	// a timeout could schedule a duplicate run.
	resp, err := a.c.PostOnce("plumber-workflows", body)
	if err != nil {
		e := platformUnavailable("scheduling the run", err)
		e.Fix = "The run may have been created anyway: check `sem-ai workflow list --branch " + strings.TrimPrefix(req.Reference, "refs/heads/") + "` first, then retry the same call."
		return "", "", e
	}
	switch {
	case resp.StatusCode == 200:
	case resp.StatusCode == 429:
		e := &testrun.Error{Code: testrun.CodeRateLimited, Message: "Too many runs were scheduled recently (HTTP 429).", Fix: "Wait, then retry the same call.", Retry: testrun.RetrySameCall}
		if s, err := strconv.Atoi(resp.Headers.Get("Retry-After")); err == nil {
			e.Details = map[string]any{"retry_after_s": s}
			e.Fix = fmt.Sprintf("Wait %d seconds, then retry the same call.", s)
		}
		return "", "", e
	case resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404:
		return "", "", notAuthorized(resp.StatusCode, "project.job.rerun")
	case resp.StatusCode >= 500:
		e := platformUnavailable("scheduling the run", fmt.Errorf("HTTP %d: %s", resp.StatusCode, apiMessage(resp.Body)))
		e.Fix = "The run may have been created anyway: check `sem-ai workflow list` first, then retry the same call."
		return "", "", e
	default:
		return "", "", &testrun.Error{
			Code:    testrun.CodeRequestRejected,
			Message: fmt.Sprintf("Semaphore rejected the run (HTTP %d): %s.", resp.StatusCode, apiMessage(resp.Body)),
			Fix:     "Check that the branch and commit exist on the remote the project builds from, then rerun.",
			Retry:   testrun.RetryAfterFix,
		}
	}
	var out struct {
		WorkflowID string `json:"workflow_id"`
		PipelineID string `json:"pipeline_id"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.WorkflowID == "" {
		return "", "", platformUnavailable("reading the schedule response", fmt.Errorf("unexpected body %q", string(resp.Body)))
	}
	return out.WorkflowID, out.PipelineID, nil
}

func apiMessage(body []byte) string {
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &m) == nil && m.Message != "" {
		return m.Message
	}
	var s string
	if json.Unmarshal(body, &s) == nil && s != "" {
		return s
	}
	return strings.TrimSpace(string(body))
}

func (a *semAPI) Workflow(wfID string) (testrun.WorkflowInfo, *testrun.Error) {
	resp, err := a.c.Get("plumber-workflows", url.PathEscape(wfID))
	if err != nil {
		return testrun.WorkflowInfo{}, platformUnavailable("describing run "+wfID, err)
	}
	switch {
	case resp.StatusCode == 404 || resp.StatusCode == 400:
		return testrun.WorkflowInfo{}, testrun.RunNotFound(wfID)
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return testrun.WorkflowInfo{}, notAuthorized(resp.StatusCode, "project.view")
	case resp.StatusCode != 200:
		return testrun.WorkflowInfo{}, platformUnavailable("describing run "+wfID, fmt.Errorf("HTTP %d", resp.StatusCode))
	}
	var w struct {
		Workflow struct {
			WfID         string          `json:"wf_id"`
			InitialPplID string          `json:"initial_ppl_id"`
			ProjectID    string          `json:"project_id"`
			BranchName   string          `json:"branch_name"`
			CommitSHA    string          `json:"commit_sha"`
			CreatedAt    json.RawMessage `json:"created_at"`
		} `json:"workflow"`
	}
	if err := json.Unmarshal(resp.Body, &w); err != nil {
		return testrun.WorkflowInfo{}, platformUnavailable("reading run "+wfID, err)
	}
	return testrun.WorkflowInfo{
		ID:                firstNonEmptyStr(w.Workflow.WfID, wfID),
		InitialPipelineID: w.Workflow.InitialPplID,
		ProjectID:         w.Workflow.ProjectID,
		Branch:            w.Workflow.BranchName,
		CommitSHA:         w.Workflow.CommitSHA,
		CreatedAt:         parseAPITime(w.Workflow.CreatedAt),
	}, nil
}

func (a *semAPI) Pipeline(pplID string) (*testrun.Snapshot, *testrun.Error) {
	params := url.Values{}
	params.Set("detailed", "true")
	resp, err := a.c.ListWithParams("pipelines/"+url.PathEscape(pplID), params)
	if err != nil {
		return nil, platformUnavailable("describing pipeline "+pplID, err)
	}
	switch {
	case resp.StatusCode == 404:
		return nil, testrun.RunNotFound(pplID)
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return nil, notAuthorized(resp.StatusCode, "project.view")
	case resp.StatusCode != 200:
		return nil, platformUnavailable("describing pipeline "+pplID, fmt.Errorf("HTTP %d", resp.StatusCode))
	}
	return parsePipelineSnapshot(resp.Body)
}

// parsePipelineSnapshot reads GET /pipelines/<id>?detailed=true.
func parsePipelineSnapshot(body []byte) (*testrun.Snapshot, *testrun.Error) {
	var d struct {
		Pipeline struct {
			PplID        string          `json:"ppl_id"`
			WfID         string          `json:"wf_id"`
			ProjectID    string          `json:"project_id"`
			BranchName   string          `json:"branch_name"`
			CommitSHA    string          `json:"commit_sha"`
			State        string          `json:"state"`
			Result       string          `json:"result"`
			ResultReason string          `json:"result_reason"`
			Error        string          `json:"error_description"`
			CreatedAt    json.RawMessage `json:"created_at"`
			RunningAt    json.RawMessage `json:"running_at"`
			DoneAt       json.RawMessage `json:"done_at"`
			EnvVars      []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"env_vars"`
		} `json:"pipeline"`
		Blocks []struct {
			Name string `json:"name"`
			Jobs []struct {
				Name   string `json:"name"`
				JobID  string `json:"job_id"`
				Status string `json:"status"`
				Result string `json:"result"`
			} `json:"jobs"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, platformUnavailable("reading the pipeline", err)
	}
	p := d.Pipeline
	snap := &testrun.Snapshot{
		WorkflowID:       p.WfID,
		PipelineID:       p.PplID,
		ProjectID:        p.ProjectID,
		Branch:           p.BranchName,
		CommitSHA:        p.CommitSHA,
		State:            strings.ToLower(p.State),
		Result:           strings.ToLower(p.Result),
		ResultReason:     strings.ToLower(p.ResultReason),
		ErrorDescription: p.Error,
		CreatedAt:        parseAPITime(p.CreatedAt),
		RunningAt:        parseAPITime(p.RunningAt),
		DoneAt:           parseAPITime(p.DoneAt),
	}
	for _, ev := range p.EnvVars {
		if ev.Name == testrun.SelectionParam {
			snap.Selection = ev.Value
		}
	}
	for _, b := range d.Blocks {
		for _, j := range b.Jobs {
			snap.Jobs = append(snap.Jobs, testrun.JobSnapshot{
				Block:  b.Name,
				Name:   j.Name,
				ID:     j.JobID,
				Status: strings.ToLower(j.Status),
				Result: strings.ToLower(j.Result),
			})
		}
	}
	return snap, nil
}

// parseAPITime accepts the timestamp shapes the API uses: a protobuf
// {"seconds": N} object, an RFC 3339 string, or Elixir's
// "2006-01-02 15:04:05.000000Z". The Unix epoch means "not set".
func parseAPITime(raw json.RawMessage) time.Time {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}
	}
	var t time.Time
	var obj struct {
		Seconds int64 `json:"seconds"`
		Nanos   int64 `json:"nanos"`
	}
	var s string
	var n float64
	switch {
	case json.Unmarshal(raw, &s) == nil:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999Z", "2006-01-02 15:04:05Z", "2006-01-02 15:04:05.999999Z07:00"} {
			if p, err := time.Parse(layout, s); err == nil {
				t = p
				break
			}
		}
	case json.Unmarshal(raw, &obj) == nil:
		t = time.Unix(obj.Seconds, obj.Nanos)
	case json.Unmarshal(raw, &n) == nil:
		t = time.Unix(int64(n), 0)
	}
	if t.Unix() <= 0 {
		return time.Time{}
	}
	return t
}

func (a *semAPI) JobReports(wfID, pplID string, jobIDs []string) map[string]*testparse.TestReport {
	out := map[string]*testparse.TestReport{}
	if len(jobIDs) == 0 {
		return out
	}
	var wfReport *testparse.TestReport
	if wfID != "" && pplID != "" {
		wfReport = fetchWorkflowTestResults(a.c, wfID, pplID)
	}
	for _, id := range jobIDs {
		if r := jobTestReport(a.c, wfReport, id); r != nil {
			out[id] = r
		}
	}
	return out
}

func (a *semAPI) JobFailure(jobID string) *testrun.JobFailure {
	resp, err := a.c.Get("logs", jobID)
	if err != nil {
		return nil
	}
	if resp.StatusCode == 404 {
		// The job never produced logs: it never started (quota, machine
		// type, agent lost) or was stopped first. Not the code under test.
		return &testrun.JobFailure{PlatformReason: decode404Body(resp.Body), Excerpt: "the job produced no log"}
	}
	if resp.StatusCode != 200 {
		return nil
	}
	return parseJobFailure(resp.Body)
}

// parseJobFailure finds the failing command in a job log and the tail of its
// output.
func parseJobFailure(body []byte) *testrun.JobFailure {
	var logs struct {
		Events []struct {
			Event     string `json:"event"`
			Directive string `json:"directive"`
			Output    string `json:"output"`
			ExitCode  *int   `json:"exit_code"`
		} `json:"events"`
	}
	if json.Unmarshal(body, &logs) != nil {
		return nil
	}
	f := &testrun.JobFailure{}
	var cur strings.Builder
	var failedOutput string
	for _, e := range logs.Events {
		switch e.Event {
		case "cmd_started":
			cur.Reset()
		case "cmd_output":
			cur.WriteString(e.Output)
		case "cmd_finished":
			if e.ExitCode != nil && *e.ExitCode != 0 && f.Command == "" {
				f.Command = e.Directive
				code := *e.ExitCode
				f.ExitCode = &code
				failedOutput = cur.String()
			}
		}
	}
	if f.Command == "" {
		// No failed command: keep the end of the log.
		failedOutput = cur.String()
	}
	f.Excerpt = tailLines(failedOutput, 40)
	return f
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (a *semAPI) WorkflowURL(wfID string) string {
	return fmt.Sprintf("https://%s/workflows/%s", a.host, wfID)
}

func (a *semAPI) JobURL(jobID string) string {
	if jobID == "" {
		return ""
	}
	return fmt.Sprintf("https://%s/jobs/%s", a.host, jobID)
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func firstNonEmptyStr(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
