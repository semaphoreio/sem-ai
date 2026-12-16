package cmd

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/client"
	"github.com/semaphoreio/sem-ai/pkg/config"
	"github.com/semaphoreio/sem-ai/pkg/output"
	"github.com/spf13/cobra"
)

var metricsCmd = &cobra.Command{
	Use:   "metrics",
	Short: "Job resource metrics: CPU, memory, disk, network per job and command",
}

var (
	mJobTop    int
	mJobSort   string
	mJobSeries int
	mJobRaw    bool

	mCmdProject, mCmdJob, mCmdPipeline, mCmdCommand, mCmdMatch, mCmdExit string
	mCmdJobName, mCmdBranch, mCmdMachine, mCmdFrom, mCmdTo, mCmdGroupBy  string
	mCmdSort                                                             string
	mCmdLimit                                                            int
	mCmdRaw                                                              bool

	mCmpWith string
	mCmpRuns int

	mTrendProject, mTrendMetric, mTrendJobName, mTrendCommand string
	mTrendBranch, mTrendMachine                               string
	mTrendDays                                                int
	mTrendSeries                                              bool

	mRSProject string
	mRSDays    int
	mRSRuns    int
	mRSAll     bool
)

// metricsFetch GETs a metrics path and returns the raw body of a 200. Any other
// outcome is reported through output.Error with the HTTP status and body.
func metricsFetch(path string, params url.Values) (*client.Response, error) {
	if !config.IsConfigured() {
		return nil, fmt.Errorf("not configured; run 'sem-ai connect' first")
	}
	resp, err := client.New().ListWithParams(path, params)
	if err != nil {
		output.Error("api_error", err.Error(), 1)
		return nil, err
	}
	if resp.StatusCode == 429 {
		msg := "rate limited, retry later"
		if d, ok := client.RetryAfter(resp.Headers); ok {
			msg = fmt.Sprintf("rate limited, retry after %ds", int(d.Seconds()))
		}
		output.Error("rate_limited", "HTTP 429: "+msg, 429)
		return nil, fmt.Errorf("API returned 429")
	}
	if resp.StatusCode != 200 {
		output.Error("api_error", fmt.Sprintf("HTTP %d: %s", resp.StatusCode, errorText(resp.StatusCode, resp.Body)), resp.StatusCode)
		return nil, fmt.Errorf("API returned %d", resp.StatusCode)
	}
	return resp, nil
}

// maxErrorText bounds an error body echoed to the caller.
const maxErrorText = 300

// errorText keeps API error messages short: the metrics routes answer with
// one plain line; anything else (an HTML page from a host without the
// routes) is replaced by a hint instead of being echoed whole.
func errorText(status int, body []byte) string {
	s := strings.TrimSpace(string(body))
	if strings.HasPrefix(s, "<") {
		if status == 404 {
			return "not found (job metrics may not be available on this host)"
		}
		return "unexpected non-JSON answer"
	}
	return truncRunes(s, maxErrorText)
}

func metricsGetJSON(path string, params url.Values, dst any) error {
	resp, err := metricsFetch(path, params)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(resp.Body, dst); err != nil {
		output.Error("parse_error", fmt.Sprintf("failed to decode response: %v", err), 1)
		return err
	}
	return nil
}

func metricsProject(flag string) (string, error) {
	id, err := resolveProjectID(flag)
	if err != nil {
		output.Error("project_error", err.Error(), 1)
		return "", err
	}
	return id, nil
}

func setIf(v url.Values, key, val string) {
	if val != "" {
		v.Set(key, val)
	}
}

// fromDays is the RFC 3339 start of a window of n days ending now. It stays a
// minute short of n days so that, with the server's own "now" a moment later,
// the window never exceeds the n-day maximum the server enforces.
func fromDays(n int) string {
	return time.Now().UTC().Add(-time.Duration(n) * 24 * time.Hour).Add(time.Minute).Format(time.RFC3339)
}

// ---- metrics job ----

type jobOutput struct {
	JobID         string           `json:"job_id"`
	State         string           `json:"state"`
	Summary       jobSummary       `json:"summary"`
	Commands      []compactCommand `json:"commands"`
	CommandsTotal int              `json:"commands_total"`
	Series        json.RawMessage  `json:"series,omitempty"`
	Verdict       string           `json:"verdict"`
}

func runMetricsJob(jobID string) error {
	p := url.Values{}
	p.Set("sort", mJobSort)
	if mJobRaw {
		p.Set("limit", strconv.Itoa(mJobTop))
	} else {
		p.Set("limit", "500")
	}
	resp, err := metricsFetch("metrics/jobs/"+url.PathEscape(jobID), p)
	if err != nil {
		return err
	}
	if mJobRaw {
		return emitJSON(resp)
	}
	var m apiJobMetrics
	if err := json.Unmarshal(resp.Body, &m); err != nil {
		output.Error("parse_error", fmt.Sprintf("failed to decode response: %v", err), 1)
		return err
	}
	out := jobOutput{
		JobID: m.JobID, State: m.State, Summary: summarizeJob(m.Job),
		Commands: compactCommands(m.Commands, mJobTop), CommandsTotal: m.CommandsTotal,
		Verdict: jobVerdict(m),
	}
	if mJobSeries > 0 {
		sp := url.Values{}
		sp.Set("points", strconv.Itoa(mJobSeries))
		sr, err := metricsFetch("metrics/jobs/"+url.PathEscape(jobID)+"/series", sp)
		if err != nil {
			return err
		}
		out.Series = json.RawMessage(sr.Body)
	}
	output.Result(out)
	return nil
}

// ---- metrics commands ----

type groupOut struct {
	Key        string   `json:"key"`
	Runs       float64  `json:"runs"`
	FailedRuns float64  `json:"failed_runs"`
	P50S       float64  `json:"p50_s"`
	P90S       float64  `json:"p90_s"`
	TotalS     float64  `json:"total_s"`
	CPUAvg     *float64 `json:"cpu_avg,omitempty"`
}

type cmdRowOut struct {
	JobID     string  `json:"job_id"`
	Idx       int     `json:"idx"`
	JobName   string  `json:"job_name,omitempty"`
	Text      string  `json:"text"`
	ExitCode  int     `json:"exit_code"`
	DurationS float64 `json:"duration_s"`
}

func runMetricsCommands() error {
	if mCmdLimit < 1 || mCmdLimit > maxCommandsLimit {
		msg := fmt.Sprintf("--limit must be between 1 and %d", maxCommandsLimit)
		output.Error("usage_error", msg, 1)
		return fmt.Errorf("%s", msg)
	}
	p := url.Values{}
	if mCmdJob == "" && mCmdPipeline == "" || mCmdProject != "" {
		id, err := metricsProject(mCmdProject)
		if err != nil {
			return err
		}
		p.Set("project", id)
	}
	setIf(p, "job_id", mCmdJob)
	setIf(p, "pipeline_id", mCmdPipeline)
	setIf(p, "command", mCmdCommand)
	setIf(p, "match", mCmdMatch)
	setIf(p, "exit", mCmdExit)
	setIf(p, "job_name", mCmdJobName)
	setIf(p, "branch", mCmdBranch)
	setIf(p, "machine_type", mCmdMachine)
	setIf(p, "from", mCmdFrom)
	setIf(p, "to", mCmdTo)
	setIf(p, "group_by", mCmdGroupBy)
	setIf(p, "sort", mCmdSort)
	p.Set("limit", strconv.Itoa(mCmdLimit))

	resp, err := metricsFetch("metrics/commands", p)
	if err != nil {
		return err
	}
	if mCmdRaw {
		return emitJSON(resp)
	}
	var body struct {
		Groups []struct {
			Key           string   `json:"key"`
			Runs          float64  `json:"runs"`
			FailedRuns    float64  `json:"failed_runs"`
			DurationSumMs float64  `json:"duration_sum_ms"`
			DurationP50Ms float64  `json:"duration_p50_ms"`
			DurationP90Ms float64  `json:"duration_p90_ms"`
			CPUAvg        *float64 `json:"cpu_avg"`
			ExampleText   string   `json:"example_text"`
		} `json:"groups"`
		Rows []struct {
			JobID      string  `json:"job_id"`
			Idx        int     `json:"idx"`
			JobName    string  `json:"job_name"`
			Text       string  `json:"text"`
			ExitCode   int     `json:"exit_code"`
			DurationMs float64 `json:"duration_ms"`
		} `json:"rows"`
		More bool `json:"more"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		output.Error("parse_error", fmt.Sprintf("failed to decode response: %v", err), 1)
		return err
	}
	res := map[string]any{"more": body.More}
	if body.Rows != nil {
		rows := make([]cmdRowOut, 0, len(body.Rows))
		for _, r := range body.Rows {
			rows = append(rows, cmdRowOut{JobID: r.JobID, Idx: r.Idx, JobName: r.JobName,
				Text: truncRunes(r.Text, metricsTextLimit), ExitCode: r.ExitCode, DurationS: round2(r.DurationMs / 1000)})
		}
		res["rows"] = rows
		verdict := "no matching command runs"
		if len(rows) > 0 {
			slow := rows[0]
			for _, r := range rows {
				if r.DurationS > slow.DurationS {
					slow = r
				}
			}
			verdict = fmt.Sprintf("%d runs shown; slowest '%s' %s in job %s", len(rows),
				truncRunes(slow.Text, 40), fmtDurS(slow.DurationS), slow.JobID)
		}
		res["verdict"] = verdict
		output.Result(res)
		return nil
	}
	groups := make([]groupOut, 0, len(body.Groups))
	for _, g := range body.Groups {
		label := g.Key
		if g.ExampleText != "" && (mCmdGroupBy == "" || mCmdGroupBy == "key" || mCmdGroupBy == "command") {
			label = g.ExampleText
		}
		out := groupOut{Key: truncRunes(label, metricsTextLimit), Runs: g.Runs, FailedRuns: g.FailedRuns,
			P50S: round2(g.DurationP50Ms / 1000), P90S: round2(g.DurationP90Ms / 1000), TotalS: round2(g.DurationSumMs / 1000)}
		if g.CPUAvg != nil {
			out.CPUAvg = ptr2(*g.CPUAvg)
		}
		groups = append(groups, out)
	}
	res["groups"] = groups
	if len(groups) == 0 {
		res["verdict"] = "no matching command runs"
	} else {
		g := groups[0]
		res["verdict"] = fmt.Sprintf("%s: %.0f runs, p50 %s, p90 %s, %s total",
			truncRunes(g.Key, 40), g.Runs, fmtDurS(g.P50S), fmtDurS(g.P90S), fmtDurS(g.TotalS))
	}
	output.Result(res)
	return nil
}

// ---- metrics compare ----

func medianOfRows(rows []apiJobRow) (dur, cpu, mem float64) {
	var d, c, m []float64
	for _, r := range rows {
		d = append(d, r.DurationS)
		c = append(c, r.CPUP95)
		m = append(m, r.MemMaxRatio*100)
	}
	return median(d), median(c), median(m)
}

func sideOf(s jobSummary) compareSide {
	return compareSide{DurationS: s.DurationS, CPUP95: s.CPUP95, MemPeakPct: s.MemPeakPct}
}

func runMetricsCompare(jobID string) error {
	jp := url.Values{}
	jp.Set("sort", "idx")
	jp.Set("limit", "500")
	var cur apiJobMetrics
	if err := metricsGetJSON("metrics/jobs/"+url.PathEscape(jobID), jp, &cur); err != nil {
		return err
	}
	nowSide := sideOf(summarizeJob(cur.Job))

	var (
		against string
		base    compareSide
		deltas  []commandDelta
	)
	if mCmpWith != "" {
		var other apiJobMetrics
		if err := metricsGetJSON("metrics/jobs/"+url.PathEscape(mCmpWith), jp, &other); err != nil {
			return err
		}
		against = "job " + mCmpWith
		base = sideOf(summarizeJob(other.Job))
		deltas = matchCommandsPairwise(cur.Commands, other.Commands)
	} else {
		from := fromDays(30)
		rp := url.Values{}
		rp.Set("project", cur.Job.ProjectID)
		setIf(rp, "job_name", cur.Job.JobName)
		setIf(rp, "branch", cur.Job.BranchName)
		rp.Set("group_by", "none")
		rp.Set("limit", strconv.Itoa(mCmpRuns+1))
		rp.Set("from", from)
		var runs struct {
			Rows []apiJobRow `json:"rows"`
		}
		if err := metricsGetJSON("metrics/jobs", rp, &runs); err != nil {
			return err
		}
		var rows []apiJobRow
		for _, r := range runs.Rows {
			if r.JobID != jobID && len(rows) < mCmpRuns {
				rows = append(rows, r)
			}
		}
		if len(rows) == 0 {
			output.Result(map[string]any{"job_id": jobID, "job": nowSide,
				"verdict": "no baseline runs found for this job name and branch in the last 30 days"})
			return nil
		}
		dur, cpu, mem := medianOfRows(rows)
		base = compareSide{DurationS: round2(dur), CPUP95: ptr2(cpu), MemPeakPct: ptr2(mem)}
		against = fmt.Sprintf("median of %d runs", len(rows))

		cp := url.Values{}
		cp.Set("project", cur.Job.ProjectID)
		setIf(cp, "job_name", cur.Job.JobName)
		setIf(cp, "branch", cur.Job.BranchName)
		cp.Set("group_by", "command")
		cp.Set("limit", "200")
		cp.Set("from", from)
		var cb struct {
			Groups []struct {
				Key           string  `json:"key"`
				ExampleText   string  `json:"example_text"`
				DurationP50Ms float64 `json:"duration_p50_ms"`
			} `json:"groups"`
		}
		if err := metricsGetJSON("metrics/commands", cp, &cb); err != nil {
			return err
		}
		baseMs := map[string]float64{}
		for _, g := range cb.Groups {
			baseMs[g.Key] = g.DurationP50Ms
			if g.ExampleText != "" {
				baseMs[g.ExampleText] = g.DurationP50Ms
			}
		}
		deltas = matchCommandsBaseline(cur.Commands, baseMs)
	}
	d := diffSides(nowSide, base)
	movers := topMovers(deltas, 5)
	output.Result(map[string]any{
		"job_id": jobID, "against": against, "job": nowSide, "baseline": base,
		"deltas": d, "top_commands": movers, "verdict": compareVerdict(d, against, movers),
	})
	return nil
}

// ---- metrics trend ----

var (
	trendJobMetrics   = map[string]bool{"duration": true, "cpu": true, "mem": true, "failures": true, "runs": true}
	trendUsageMetrics = map[string]bool{"cpu_util": true, "mem_ratio": true, "job_seconds": true}
)

func runMetricsTrend() error {
	metric := mTrendMetric
	if metric == "" {
		metric = "duration"
	}
	usage := trendUsageMetrics[metric]
	if !usage && !trendJobMetrics[metric] {
		msg := "--metric must be one of duration|cpu|mem|failures|runs|cpu_util|mem_ratio|job_seconds"
		output.Error("usage_error", msg, 1)
		return fmt.Errorf("%s", msg)
	}
	if mTrendCommand != "" && metric != "duration" {
		msg := "--command only supports --metric duration"
		output.Error("usage_error", msg, 1)
		return fmt.Errorf("%s", msg)
	}
	if usage && (mTrendJobName != "" || mTrendBranch != "") {
		msg := "--job-name and --branch are not supported for " + metric
		output.Error("usage_error", msg, 1)
		return fmt.Errorf("%s", msg)
	}
	projectID, err := metricsProject(mTrendProject)
	if err != nil {
		return err
	}
	days, note, maxDays := mTrendDays, "", 31
	if usage {
		maxDays = 400
	}
	if days < 1 {
		days = 1
	}
	if days > maxDays {
		days, note = maxDays, fmt.Sprintf("--days capped to %d for this source", maxDays)
	}
	p := url.Values{}
	p.Set("project", projectID)
	p.Set("from", fromDays(days))
	p.Set("group_by", "day")
	setIf(p, "machine_type", mTrendMachine)

	var pts []trendPoint
	var source string
	switch {
	case usage:
		source = "metrics/usage"
		var body struct {
			Groups []struct {
				Key        string   `json:"key"`
				JobSeconds *float64 `json:"job_seconds"`
				CPUUtil    *float64 `json:"cpu_util"`
				MemRatio   *float64 `json:"mem_ratio_avg"`
			} `json:"groups"`
		}
		if err := metricsGetJSON("metrics/usage", p, &body); err != nil {
			return err
		}
		for _, g := range body.Groups {
			v := g.JobSeconds
			switch metric {
			case "cpu_util":
				v = g.CPUUtil
			case "mem_ratio":
				v = g.MemRatio
			}
			pts = append(pts, trendPoint{Day: g.Key, Value: v})
		}
	case mTrendCommand != "":
		source = "metrics/commands"
		p.Set("command", mTrendCommand)
		setIf(p, "job_name", mTrendJobName)
		setIf(p, "branch", mTrendBranch)
		var body struct {
			Groups []struct {
				Key           string   `json:"key"`
				DurationP50Ms *float64 `json:"duration_p50_ms"`
			} `json:"groups"`
		}
		if err := metricsGetJSON("metrics/commands", p, &body); err != nil {
			return err
		}
		for _, g := range body.Groups {
			var v *float64
			if g.DurationP50Ms != nil {
				s := *g.DurationP50Ms / 1000
				v = &s
			}
			pts = append(pts, trendPoint{Day: g.Key, Value: v})
		}
	default:
		source = "metrics/jobs"
		setIf(p, "job_name", mTrendJobName)
		setIf(p, "branch", mTrendBranch)
		var body struct {
			Groups []struct {
				Key          string   `json:"key"`
				Runs         float64  `json:"runs"`
				Failed       float64  `json:"failed"`
				DurationP50S *float64 `json:"duration_p50_s"`
				CPUP95Avg    *float64 `json:"cpu_p95_avg"`
				MemRatioP90  *float64 `json:"mem_max_ratio_p90"`
			} `json:"groups"`
		}
		if err := metricsGetJSON("metrics/jobs", p, &body); err != nil {
			return err
		}
		for _, g := range body.Groups {
			var v *float64
			switch metric {
			case "duration":
				v = g.DurationP50S
			case "cpu":
				v = g.CPUP95Avg
			case "mem":
				v = g.MemRatioP90
			case "runs":
				r := g.Runs
				v = &r
			case "failures":
				if g.Runs > 0 {
					r := g.Failed / g.Runs
					v = &r
				}
			}
			pts = append(pts, trendPoint{Day: g.Key, Value: v})
		}
	}
	sort.SliceStable(pts, func(i, j int) bool { return pts[i].Day < pts[j].Day })
	res := analyzeTrend(metric, source, pts)
	res.Note = note
	if mTrendSeries {
		for i := range pts {
			if pts[i].Value != nil {
				pts[i].Value = ptr2(*pts[i].Value)
			}
		}
		if len(pts) > maxTrendSeries {
			pts = pts[len(pts)-maxTrendSeries:]
		}
		res.Series = pts
	}
	output.Result(res)
	return nil
}

// ---- metrics rightsize ----

const (
	rightsizeMaxPages = 10
	maxSeriesPoints   = 300 // metrics job --series
	maxTrendSeries    = 60  // metrics trend --series, most recent days kept
	maxCommandsLimit  = 100 // metrics commands --limit
)

func runMetricsRightsize() error {
	projectID, err := metricsProject(mRSProject)
	if err != nil {
		return err
	}
	rsDays := mRSDays
	if rsDays < 1 {
		rsDays = 1
	}
	if rsDays > 31 {
		rsDays = 31
	}
	var rows []apiJobRow
	token, truncated := "", false
	for page := 0; page < rightsizeMaxPages; page++ {
		p := url.Values{}
		p.Set("project", projectID)
		p.Set("group_by", "none")
		p.Set("limit", "100")
		p.Set("from", fromDays(rsDays))
		setIf(p, "page_token", token)
		var body struct {
			Rows          []apiJobRow `json:"rows"`
			More          bool        `json:"more"`
			NextPageToken string      `json:"next_page_token"`
		}
		if err := metricsGetJSON("metrics/jobs", p, &body); err != nil {
			return err
		}
		rows = append(rows, body.Rows...)
		if !body.More || body.NextPageToken == "" {
			break
		}
		token = body.NextPageToken
		if page == rightsizeMaxPages-1 {
			truncated = true
		}
	}
	all, skipped := rightsizeRows(rows, mRSRuns)
	shown := make([]rightsizeRow, 0, len(all))
	for _, r := range all {
		if mRSAll || r.Verdict != "ok" {
			shown = append(shown, r)
		}
	}
	sort.SliceStable(shown, func(i, j int) bool {
		if shown[i].Verdict != shown[j].Verdict {
			return rightsizeRank(shown[i].Verdict) < rightsizeRank(shown[j].Verdict)
		}
		return shown[i].JobName < shown[j].JobName
	})
	res := map[string]any{
		"days": rsDays, "jobs_analyzed": len(all), "skipped_few_runs": skipped,
		"rows": shown, "verdict": rightsizeVerdict(all),
	}
	if truncated {
		res["truncated"] = true
	}
	output.Result(res)
	return nil
}

func init() {
	jobC := &cobra.Command{
		Use:   "job <job-id>",
		Short: "Where did a job's time, CPU and memory go: summary plus the top commands, with a verdict",
		Example: `  sem-ai metrics job 5f3c1b0e-...
  sem-ai metrics job <job-id> --sort mem --top 5
  sem-ai metrics job <job-id> --series 60`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !validEnum(mJobSort, "idx", "duration", "cpu", "mem", "disk", "net") {
				output.Error("usage_error", "--sort must be one of idx|duration|cpu|mem|disk|net", 1)
				return fmt.Errorf("invalid --sort")
			}
			if mJobSeries < 0 || mJobSeries > maxSeriesPoints {
				msg := fmt.Sprintf("--series must be between 0 and %d", maxSeriesPoints)
				output.Error("usage_error", msg, 1)
				return fmt.Errorf("%s", msg)
			}
			if mJobTop < 1 || mJobTop > 500 {
				output.Error("usage_error", "--top must be between 1 and 500", 1)
				return fmt.Errorf("invalid --top")
			}
			return runMetricsJob(args[0])
		},
	}
	jobC.Flags().IntVar(&mJobTop, "top", 10, "number of commands to show")
	jobC.Flags().StringVar(&mJobSort, "sort", "duration", "command order: idx|duration|cpu|mem|disk|net")
	jobC.Flags().IntVar(&mJobSeries, "series", 0, "also fetch the time series with this many points (1-300, 0 = off)")
	jobC.Flags().BoolVar(&mJobRaw, "raw", false, "print the API response unchanged")

	cmdsC := &cobra.Command{
		Use:   "commands",
		Short: "Which shell commands are slow, heavy or failing across many runs of a project, job or pipeline",
		Example: `  sem-ai metrics commands --project my-project --sort total_time
  sem-ai metrics commands --command "docker push" --match contains --from 2026-12-01
  sem-ai metrics commands --job <job-id> --group-by none`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runMetricsCommands() },
	}
	f := cmdsC.Flags()
	f.StringVar(&mCmdProject, "project", "", "project name or ID (default: current repo's project)")
	f.StringVar(&mCmdJob, "job", "", "restrict to one job ID")
	f.StringVar(&mCmdPipeline, "pipeline", "", "restrict to one pipeline ID")
	f.StringVar(&mCmdCommand, "command", "", "command text to look for")
	f.StringVar(&mCmdMatch, "match", "", "how --command matches: key|exact|prefix|contains")
	f.StringVar(&mCmdExit, "exit", "", "exit filter: any|zero|nonzero")
	f.StringVar(&mCmdJobName, "job-name", "", "job name")
	f.StringVar(&mCmdBranch, "branch", "", "branch name")
	f.StringVar(&mCmdMachine, "machine-type", "", "machine type")
	f.StringVar(&mCmdFrom, "from", "", "start: RFC3339 or YYYY-MM-DD (default last 7 days, max 31)")
	f.StringVar(&mCmdTo, "to", "", "end: RFC3339 or YYYY-MM-DD")
	f.StringVar(&mCmdGroupBy, "group-by", "", "key|command|project|job_name|branch|machine_type|day|none (default key)")
	f.StringVar(&mCmdSort, "sort", "", "total_time|p90|runs|failed|cpu|mem|key")
	f.IntVar(&mCmdLimit, "limit", 10, "max groups or rows (1-100)")
	f.BoolVar(&mCmdRaw, "raw", false, "print the API response unchanged")

	cmpC := &cobra.Command{
		Use:   "compare <job-id>",
		Short: "Is this job slower or heavier than usual: compare it to another job or to the recent runs of the same job and branch",
		Example: `  sem-ai metrics compare <job-id>
  sem-ai metrics compare <job-id> --runs 50
  sem-ai metrics compare <job-id> --with <other-job-id>`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if mCmpRuns < 1 || mCmpRuns > 99 {
				output.Error("usage_error", "--runs must be between 1 and 99", 1)
				return fmt.Errorf("invalid --runs")
			}
			return runMetricsCompare(args[0])
		},
	}
	cmpC.Flags().StringVar(&mCmpWith, "with", "", "another job ID to compare against (default: baseline of recent runs)")
	cmpC.Flags().IntVar(&mCmpRuns, "runs", 20, "baseline size: recent runs of the same job name and branch")

	trendC := &cobra.Command{
		Use:   "trend",
		Short: "Did a duration, CPU, memory, failure or usage number shift, and on which day: change-point analysis over daily values",
		Example: `  sem-ai metrics trend --metric duration --job-name tests --branch main
  sem-ai metrics trend --command "bundle exec rspec" --days 30
  sem-ai metrics trend --metric cpu_util --days 90`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runMetricsTrend() },
	}
	tf := trendC.Flags()
	tf.StringVar(&mTrendProject, "project", "", "project name or ID (default: current repo's project)")
	tf.StringVar(&mTrendMetric, "metric", "duration", "jobs: duration|cpu|mem|failures|runs; commands: duration; usage: cpu_util|mem_ratio|job_seconds")
	tf.StringVar(&mTrendJobName, "job-name", "", "job name")
	tf.StringVar(&mTrendCommand, "command", "", "trend one command's duration instead of jobs")
	tf.StringVar(&mTrendBranch, "branch", "", "branch name")
	tf.StringVar(&mTrendMachine, "machine-type", "", "machine type")
	tf.IntVar(&mTrendDays, "days", 30, "window in days (max 31 for jobs and commands, 400 for usage metrics)")
	tf.BoolVar(&mTrendSeries, "series", false, "include the daily values (most recent 60)")

	rsC := &cobra.Command{
		Use:   "rightsize",
		Short: "Which jobs run on a machine that is too big or too small, judged from recent CPU and memory peaks",
		Example: `  sem-ai metrics rightsize --project my-project
  sem-ai metrics rightsize --days 30 --runs 50 --all`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runMetricsRightsize() },
	}
	rsC.Flags().StringVar(&mRSProject, "project", "", "project name or ID (default: current repo's project)")
	rsC.Flags().IntVar(&mRSDays, "days", 14, "look-back window in days (max 31)")
	rsC.Flags().IntVar(&mRSRuns, "runs", 20, "most recent runs per job and machine type to judge")
	rsC.Flags().BoolVar(&mRSAll, "all", false, "also list jobs that are fine")

	metricsCmd.AddCommand(jobC, cmdsC, cmpC, trendC, rsC)
	rootCmd.AddCommand(metricsCmd)
}

func validEnum(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}
