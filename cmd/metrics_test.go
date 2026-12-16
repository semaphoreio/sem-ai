package cmd

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/client"

	"github.com/spf13/cobra"
)

// metricsMock serves the project lookup plus the given metrics routes, and
// records every request. routes maps a request path to a JSON body or, with a
// non-200 status, to a text/plain body.
type metricsRoute struct {
	status int
	body   any
	text   string
}

func metricsServer(t *testing.T, routes map[string]metricsRoute) *[]capturedReq {
	t.Helper()
	var mu sync.Mutex
	reqs, _, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/v1alpha/projects/proj-1" {
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"id": "proj-uuid"}})
			return
		}
		rt, ok := routes[r.URL.Path]
		if !ok {
			w.WriteHeader(500)
			w.Write([]byte("unexpected " + r.URL.Path))
			return
		}
		if rt.status != 0 && rt.status != 200 {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(rt.status)
			w.Write([]byte(rt.text))
			return
		}
		writeJSON(w, 200, rt.body)
	})
	return reqs
}

func lastReq(t *testing.T, reqs *[]capturedReq, path string) capturedReq {
	t.Helper()
	return find(t, reqs, "GET", path)
}

func jobBody(state string) map[string]any {
	return map[string]any{
		"job_id": "j1", "state": state, "commands_total": 2,
		"job": map[string]any{
			"project_id": "proj-uuid", "job_name": "tests", "branch_name": "main", "machine_type": "x1-standard-4",
			"result": "passed", "duration_s": 100.0,
			"resources": map[string]any{"ncpu": 4.0, "cpu_core_s": 100.0, "cpu_p95": 50.0, "mem_max_ratio": 0.5, "mem_max_bytes": 1048576.0},
		},
		"commands": []map[string]any{
			{"idx": 0, "text": "checkout", "duration_ms": 1000.0},
			{"idx": 1, "text": strings.Repeat("make ", 40), "duration_ms": 60000.0, "mem_max_bytes": 5242880.0},
		},
	}
}

func TestMetricsJob_RequestAndCompactOutput(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/jobs/j1": {body: jobBody("finished")},
	})
	out, err := executeCobra([]string{"metrics", "job", "j1", "--sort", "mem", "--top", "1"})
	if err != nil {
		t.Fatalf("err %v: %s", err, out)
	}
	q := lastReq(t, reqs, "/api/v1alpha/metrics/jobs/j1").Query
	if q.Get("sort") != "mem" || q.Get("limit") != "500" {
		t.Errorf("query: %v", q)
	}
	for _, want := range []string{`"cpu_avg": 25`, `"mem_peak_pct": 50`, `"verdict"`, `"commands_total": 2`} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %s:\n%s", want, out)
		}
	}
	if strings.Count(out, `"idx"`) != 1 {
		t.Errorf("--top 1 must show one command:\n%s", out)
	}
	if strings.Contains(out, strings.Repeat("make ", 30)) {
		t.Errorf("command text not truncated:\n%s", out)
	}
	if count(reqs, "GET", "/api/v1alpha/metrics/jobs/j1/series") != 0 {
		t.Error("series must not be fetched by default")
	}
}

func TestMetricsJob_SeriesFlag(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/jobs/j1":        {body: jobBody("running")},
		"/api/v1alpha/metrics/jobs/j1/series": {body: map[string]any{"t": []int{1, 2}}},
	})
	out, err := executeCobra([]string{"metrics", "job", "j1", "--series", "60"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if lastReq(t, reqs, "/api/v1alpha/metrics/jobs/j1/series").Query.Get("points") != "60" {
		t.Error("points not sent")
	}
	if !strings.Contains(out, `"series"`) || !strings.Contains(out, "running") {
		t.Errorf("output: %s", out)
	}
}

func TestMetricsJob_RawPassesLongTextThrough(t *testing.T) {
	metricsServer(t, map[string]metricsRoute{"/api/v1alpha/metrics/jobs/j1": {body: jobBody("finished")}})
	out, err := executeCobra([]string{"metrics", "job", "j1", "--raw"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, strings.Repeat("make ", 40)) || strings.Contains(out, `"verdict"`) {
		t.Errorf("--raw must print the body untouched: %s", out)
	}
}

func TestMetricsJob_InvalidSort(t *testing.T) {
	reqs := metricsServer(t, nil)
	if _, err := executeCobra([]string{"metrics", "job", "j1", "--sort", "bogus"}); err == nil {
		t.Fatal("expected error")
	}
	if len(*reqs) != 0 {
		t.Error("no request should be sent for a bad flag")
	}
}

func TestMetricsErrorPassthrough(t *testing.T) {
	metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/jobs/gone": {status: 404, text: "job not found"},
		"/api/v1alpha/metrics/commands":  {status: 422, text: "query too broad: narrow the time range"},
		"/api/v1alpha/metrics/jobs/nope": {status: 401, text: "no permission"},
	})
	out, err := executeCobra([]string{"metrics", "job", "gone"})
	if err == nil || !strings.Contains(out, "404") || !strings.Contains(out, "job not found") {
		t.Errorf("404: err=%v out=%s", err, out)
	}
	out, err = executeCobra([]string{"metrics", "commands", "--project", "proj-1"})
	if err == nil || !strings.Contains(out, "422") || !strings.Contains(out, "query too broad: narrow the time range") {
		t.Errorf("422: err=%v out=%s", err, out)
	}
	out, err = executeCobra([]string{"metrics", "compare", "nope"})
	if err == nil || !strings.Contains(out, "401") {
		t.Errorf("401: err=%v out=%s", err, out)
	}
}

func TestMetricsCommands_ParamsAndGroupOutput(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/commands": {body: map[string]any{"more": false, "groups": []map[string]any{
			{"key": "k1", "runs": 312, "failed_runs": 3, "duration_sum_ms": 12600000.0, "duration_p50_ms": 41000.0,
				"duration_p90_ms": 80000.0, "example_text": "docker push"},
		}}},
	})
	out, err := executeCobra([]string{"metrics", "commands", "--project", "proj-1", "--command", "docker push",
		"--match", "contains", "--exit", "zero", "--job-name", "build", "--branch", "main", "--machine-type", "x1-standard-4",
		"--from", "2026-12-01", "--to", "2026-12-08", "--group-by", "key", "--sort", "total_time", "--limit", "5"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	q := lastReq(t, reqs, "/api/v1alpha/metrics/commands").Query
	want := map[string]string{"project": "proj-uuid", "command": "docker push", "match": "contains", "exit": "zero",
		"job_name": "build", "branch": "main", "machine_type": "x1-standard-4", "from": "2026-12-01", "to": "2026-12-08",
		"group_by": "key", "sort": "total_time", "limit": "5"}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q want %q", k, q.Get(k), v)
		}
	}
	if !strings.Contains(out, "docker push: 312 runs, p50 41s, p90 1m20s, 3.5h total") {
		t.Errorf("verdict missing:\n%s", out)
	}
}

func TestMetricsCommands_JobScopeNeedsNoProject(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/commands": {body: map[string]any{"more": false, "rows": []map[string]any{
			{"job_id": "j1", "idx": 1, "text": "make", "duration_ms": 2000.0},
		}}},
	})
	out, err := executeCobra([]string{"metrics", "commands", "--job", "j1", "--group-by", "none"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	q := lastReq(t, reqs, "/api/v1alpha/metrics/commands").Query
	if q.Get("job_id") != "j1" || q.Has("project") || q.Get("limit") != "10" {
		t.Errorf("query: %v", q)
	}
	if !strings.Contains(out, "slowest 'make' 2s") {
		t.Errorf("out: %s", out)
	}
}

func baselineRoutes() map[string]metricsRoute {
	return map[string]metricsRoute{
		"/api/v1alpha/metrics/jobs/j1": {body: map[string]any{
			"job_id": "j1", "state": "finished",
			"job": map[string]any{"project_id": "proj-uuid", "job_name": "tests", "branch_name": "main", "duration_s": 138.0,
				"resources": map[string]any{"ncpu": 4.0, "cpu_p95": 60.0, "mem_max_ratio": 0.5}},
			"commands": []map[string]any{{"idx": 0, "text": "bundle exec rspec", "duration_ms": 400000.0}},
		}},
		"/api/v1alpha/metrics/jobs": {body: map[string]any{"rows": []map[string]any{
			{"job_id": "j1", "duration_s": 999.0},
			{"job_id": "a", "duration_s": 90.0, "cpu_p95": 40.0, "mem_max_ratio": 0.4},
			{"job_id": "b", "duration_s": 100.0, "cpu_p95": 50.0, "mem_max_ratio": 0.4},
			{"job_id": "c", "duration_s": 110.0, "cpu_p95": 60.0, "mem_max_ratio": 0.4},
		}}},
		"/api/v1alpha/metrics/commands": {body: map[string]any{"groups": []map[string]any{
			{"key": "bundle exec rspec", "duration_p50_ms": 270000.0},
		}}},
	}
}

func TestMetricsCompare_BaselineRequests(t *testing.T) {
	reqs := metricsServer(t, baselineRoutes())
	out, err := executeCobra([]string{"metrics", "compare", "j1", "--runs", "3"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	jq := lastReq(t, reqs, "/api/v1alpha/metrics/jobs").Query
	for k, v := range map[string]string{"project": "proj-uuid", "job_name": "tests", "branch": "main", "group_by": "none", "limit": "4"} {
		if jq.Get(k) != v {
			t.Errorf("jobs %s = %q want %q", k, jq.Get(k), v)
		}
	}
	if jq.Get("from") == "" {
		t.Error("from missing")
	}
	cq := lastReq(t, reqs, "/api/v1alpha/metrics/commands").Query
	for k, v := range map[string]string{"project": "proj-uuid", "job_name": "tests", "branch": "main", "group_by": "command", "limit": "200"} {
		if cq.Get(k) != v {
			t.Errorf("commands %s = %q want %q", k, cq.Get(k), v)
		}
	}
	// the job itself (999s) must be excluded from the median: median of 90,100,110 = 100 -> +38%
	if !strings.Contains(out, "duration +38% vs median of 3 runs; 'bundle exec rspec' +2m10s") {
		t.Errorf("verdict:\n%s", out)
	}
}

func TestMetricsCompare_WithOtherJobSkipsBaselineQueries(t *testing.T) {
	routes := baselineRoutes()
	routes["/api/v1alpha/metrics/jobs/j2"] = metricsRoute{body: map[string]any{
		"job_id": "j2", "state": "finished",
		"job":      map[string]any{"job_name": "tests", "duration_s": 100.0, "resources": map[string]any{"cpu_p95": 50.0, "mem_max_ratio": 0.4}},
		"commands": []map[string]any{{"idx": 0, "text": "bundle exec rspec", "duration_ms": 100000.0}},
	}}
	reqs := metricsServer(t, routes)
	out, err := executeCobra([]string{"metrics", "compare", "j1", "--with", "j2"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if count(reqs, "GET", "/api/v1alpha/metrics/jobs") != 0 || count(reqs, "GET", "/api/v1alpha/metrics/commands") != 0 {
		t.Error("--with must not query baselines")
	}
	if lastReq(t, reqs, "/api/v1alpha/metrics/jobs/j2").Query.Get("limit") != "500" {
		t.Error("limit 500 expected for both jobs")
	}
	if !strings.Contains(out, "vs job j2") || !strings.Contains(out, "'bundle exec rspec' +5m0s") {
		t.Errorf("out:\n%s", out)
	}
}

func TestMetricsCompare_NoBaselineRuns(t *testing.T) {
	routes := baselineRoutes()
	routes["/api/v1alpha/metrics/jobs"] = metricsRoute{body: map[string]any{"rows": []map[string]any{{"job_id": "j1"}}}}
	metricsServer(t, routes)
	out, err := executeCobra([]string{"metrics", "compare", "j1"})
	if err != nil || !strings.Contains(out, "no baseline runs") {
		t.Errorf("err=%v out=%s", err, out)
	}
}

func dayGroups(vals ...any) []map[string]any {
	out := make([]map[string]any, len(vals))
	for i, v := range vals {
		out[i] = map[string]any{"key": "2026-12-0" + string(rune('1'+i)), "runs": 1, "failed": 0, "duration_p50_s": v}
	}
	return out
}

// windowDays asserts `from` is RFC 3339 (a bare date would start at midnight and
// overshoot the server's maximum) and returns the window up to now.
func windowDays(t *testing.T, from string) time.Duration {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, from)
	if err != nil {
		t.Fatalf("from %q is not RFC 3339: %v", from, err)
	}
	return time.Since(ts)
}

func TestMetricsTrend_WindowStaysWithinServerMax(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/jobs":  {body: map[string]any{"groups": dayGroups(10, 20)}},
		"/api/v1alpha/metrics/usage": {body: map[string]any{"groups": []map[string]any{{"key": "2026-12-01", "cpu_util": 10.0}}}},
	})
	cases := []struct {
		args []string
		path string
		max  time.Duration
	}{
		{[]string{"--days", "31"}, "/api/v1alpha/metrics/jobs", 31 * 24 * time.Hour},
		{[]string{"--days", "90"}, "/api/v1alpha/metrics/jobs", 31 * 24 * time.Hour},
		{[]string{"--days", "400", "--metric", "cpu_util"}, "/api/v1alpha/metrics/usage", 400 * 24 * time.Hour},
		{[]string{"--days", "1"}, "/api/v1alpha/metrics/jobs", 24 * time.Hour},
	}
	for _, c := range cases {
		args := append([]string{"metrics", "trend", "--project", "proj-1"}, c.args...)
		if out, err := executeCobra(args); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		var from string
		for _, r := range *reqs {
			if r.Method == "GET" && r.Path == c.path {
				from = r.Query.Get("from")
			}
		}
		w := windowDays(t, from)
		// the server measures to-from with its own now, a moment later
		if w+5*time.Second > c.max || w < c.max-5*time.Minute {
			t.Errorf("%v: window %v, want just under %v", c.args, w, c.max)
		}
	}
}

func TestMetricsTrend_JobsRequestAndResult(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/jobs": {body: map[string]any{"groups": dayGroups(10, 10, nil, 20, 20)}},
	})
	out, err := executeCobra([]string{"metrics", "trend", "--project", "proj-1", "--job-name", "tests", "--branch", "main", "--days", "90"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	q := lastReq(t, reqs, "/api/v1alpha/metrics/jobs").Query
	if q.Get("group_by") != "day" || q.Get("job_name") != "tests" || q.Get("branch") != "main" || q.Get("project") != "proj-uuid" {
		t.Errorf("query %v", q)
	}
	if !strings.Contains(out, `"direction": "up"`) || !strings.Contains(out, "capped to 31") {
		t.Errorf("out:\n%s", out)
	}
	if strings.Contains(out, `"series"`) {
		t.Error("series must be omitted by default")
	}
}

func TestMetricsTrend_CommandAndUsageSources(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/commands": {body: map[string]any{"groups": []map[string]any{
			{"key": "2026-12-01", "duration_p50_ms": 1000.0}, {"key": "2026-12-02", "duration_p50_ms": 1000.0},
			{"key": "2026-12-03", "duration_p50_ms": 3000.0}, {"key": "2026-12-04", "duration_p50_ms": 3000.0}}}},
		"/api/v1alpha/metrics/usage": {body: map[string]any{"groups": []map[string]any{
			{"key": "2026-12-01", "cpu_util": 10.0}, {"key": "2026-12-02", "cpu_util": 10.0},
			{"key": "2026-12-03", "cpu_util": 40.0}, {"key": "2026-12-04", "cpu_util": nil}, {"key": "2026-12-05", "cpu_util": 40.0}}}},
	})
	out, err := executeCobra([]string{"metrics", "trend", "--project", "proj-1", "--command", "make test", "--series"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if lastReq(t, reqs, "/api/v1alpha/metrics/commands").Query.Get("command") != "make test" ||
		lastReq(t, reqs, "/api/v1alpha/metrics/commands").Query.Get("group_by") != "day" {
		t.Error("command query wrong")
	}
	if !strings.Contains(out, `"series"`) || !strings.Contains(out, `"direction": "up"`) {
		t.Errorf("out:\n%s", out)
	}
	out, err = executeCobra([]string{"metrics", "trend", "--project", "proj-1", "--metric", "cpu_util", "--days", "200"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if count(reqs, "GET", "/api/v1alpha/metrics/usage") != 1 || !strings.Contains(out, "metrics/usage") || strings.Contains(out, "capped") {
		t.Errorf("usage out:\n%s", out)
	}
}

func TestMetricsTrend_BadCombos(t *testing.T) {
	reqs := metricsServer(t, nil)
	for _, args := range [][]string{
		{"metrics", "trend", "--metric", "bogus"},
		{"metrics", "trend", "--command", "x", "--metric", "cpu"},
		{"metrics", "trend", "--metric", "cpu_util", "--branch", "main"},
	} {
		if _, err := executeCobra(args); err == nil {
			t.Errorf("%v should fail", args)
		}
	}
	if len(*reqs) != 0 {
		t.Errorf("no request expected, got %+v", *reqs)
	}
}

func rsRows(job, mt string, n int, cpu, mem float64) []map[string]any {
	var rows []map[string]any
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{"job_id": job, "job_name": job, "machine_type": mt, "ncpu": 4.0,
			"started_at": "2026-12-01T00:00:0" + string(rune('0'+i)) + "Z", "cpu_p95": cpu, "mem_max_ratio": mem})
	}
	return rows
}

func TestMetricsRightsize_PagesAndVerdict(t *testing.T) {
	var mu sync.Mutex
	pages := 0
	reqs, _, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/v1alpha/projects/proj-1" {
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"id": "proj-uuid"}})
			return
		}
		pages++
		if r.URL.Query().Get("page_token") == "" {
			writeJSON(w, 200, map[string]any{"rows": rsRows("idle", "x1-standard-4", 6, 10, 0.1), "more": true, "next_page_token": "t2"})
			return
		}
		writeJSON(w, 200, map[string]any{"rows": rsRows("fine", "x1-standard-4", 6, 60, 0.6), "more": false})
	})
	out, err := executeCobra([]string{"metrics", "rightsize", "--project", "proj-1", "--days", "7"})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if pages != 2 {
		t.Errorf("pages = %d", pages)
	}
	first := (*reqs)[1].Query
	if w := windowDays(t, first.Get("from")); w > 7*24*time.Hour || w < 7*24*time.Hour-5*time.Minute {
		t.Errorf("rightsize --days 7 window = %v", w)
	}
	if first.Get("group_by") != "none" || first.Get("limit") != "100" || first.Get("project") != "proj-uuid" {
		t.Errorf("query %v", first)
	}
	if !strings.Contains(out, "1 job could run one size down") || !strings.Contains(out, "x1-standard-2") {
		t.Errorf("out:\n%s", out)
	}
	if strings.Contains(out, `"job_name": "fine"`) {
		t.Error("ok jobs hidden without --all")
	}
	out, _ = executeCobra([]string{"metrics", "rightsize", "--project", "proj-1", "--all"})
	if !strings.Contains(out, `"job_name": "fine"`) {
		t.Errorf("--all should list ok jobs:\n%s", out)
	}
}

func TestMetricsRightsize_StopsAtTenPages(t *testing.T) {
	var mu sync.Mutex
	pages := 0
	apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/v1alpha/projects/proj-1" {
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"id": "proj-uuid"}})
			return
		}
		pages++
		writeJSON(w, 200, map[string]any{"rows": []map[string]any{}, "more": true, "next_page_token": "again"})
	})
	out, err := executeCobra([]string{"metrics", "rightsize", "--project", "proj-1"})
	if err != nil || pages != 10 || !strings.Contains(out, `"truncated": true`) {
		t.Errorf("err=%v pages=%d out=%s", err, pages, out)
	}
}

func TestMetricsToolsExposedViaMCP(t *testing.T) {
	seen := map[string]bool{}
	eachToolLeaf(rootCmd, "", func(leaf *cobra.Command, name string) {
		seen[name] = true
		if strings.HasPrefix(name, "metrics_") {
			buildMCPTool(leaf, name)
			if leaf.Short == "" || leaf.Example == "" {
				t.Errorf("%s needs Short and Example", name)
			}
		}
	})
	for _, n := range []string{"metrics_job", "metrics_commands", "metrics_compare", "metrics_trend", "metrics_rightsize"} {
		if !seen[n] {
			t.Errorf("MCP tool %s missing", n)
		}
	}
}

func TestMetricsJob_SeriesCap(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/jobs/j1":        {body: jobBody("finished")},
		"/api/v1alpha/metrics/jobs/j1/series": {body: map[string]any{"t": []int{1}}},
	})
	if out, err := executeCobra([]string{"metrics", "job", "j1", "--series", "301"}); err == nil || !strings.Contains(out, "300") {
		t.Errorf("301 must be rejected: err=%v out=%s", err, out)
	}
	if len(*reqs) != 0 {
		t.Error("rejected call must not hit the API")
	}
	if out, err := executeCobra([]string{"metrics", "job", "j1", "--series", "300"}); err != nil {
		t.Errorf("300 must pass: %v %s", err, out)
	}
	if lastReq(t, reqs, "/api/v1alpha/metrics/jobs/j1/series").Query.Get("points") != "300" {
		t.Error("points=300 expected")
	}
}

func TestMetricsJob_RawSendsTopAsLimit(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{"/api/v1alpha/metrics/jobs/j1": {body: jobBody("finished")}})
	if out, err := executeCobra([]string{"metrics", "job", "j1", "--raw", "--top", "3"}); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if got := lastReq(t, reqs, "/api/v1alpha/metrics/jobs/j1").Query.Get("limit"); got != "3" {
		t.Errorf("raw limit = %s, want 3", got)
	}
	if _, err := executeCobra([]string{"metrics", "job", "j1", "--top", "501"}); err == nil {
		t.Error("--top 501 must be rejected")
	}
}

func TestMetricsCommands_LimitCap(t *testing.T) {
	reqs := metricsServer(t, map[string]metricsRoute{
		"/api/v1alpha/metrics/commands": {body: map[string]any{"groups": []any{}}},
	})
	if _, err := executeCobra([]string{"metrics", "commands", "--job", "j1", "--raw", "--limit", "101"}); err == nil {
		t.Error("--limit 101 must be rejected")
	}
	if len(*reqs) != 0 {
		t.Error("rejected call must not hit the API")
	}
	if _, err := executeCobra([]string{"metrics", "commands", "--job", "j1", "--raw", "--limit", "100"}); err != nil {
		t.Errorf("100 must pass: %v", err)
	}
}

func TestMetricsTrend_SeriesKeepsMostRecent60(t *testing.T) {
	var groups []map[string]any
	for i := 0; i < 80; i++ {
		d := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
		groups = append(groups, map[string]any{"key": d, "runs": 1, "duration_p50_s": 10.0})
	}
	metricsServer(t, map[string]metricsRoute{"/api/v1alpha/metrics/usage": {body: map[string]any{"groups": []any{}}},
		"/api/v1alpha/metrics/jobs": {body: map[string]any{"groups": groups}}})
	out, err := executeCobra([]string{"metrics", "trend", "--project", "proj-1", "--series"})
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if n := strings.Count(out, `"day"`); n != 60 {
		t.Errorf("series points = %d, want 60", n)
	}
	if strings.Contains(out, "2026-10-01") || !strings.Contains(out, "2026-12-19") {
		t.Errorf("must keep the most recent days:\n%s", out)
	}
	if !strings.Contains(out, `"points": 80`) {
		t.Error("analysis must still use all points")
	}
}

func TestMetricsRateLimited(t *testing.T) {
	prev := client.SleepForTest(func(time.Duration) {})
	t.Cleanup(func() { client.SleepForTest(prev) })
	var mu sync.Mutex
	calls := 0
	apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
	})
	out, err := executeCobra([]string{"metrics", "job", "j1"})
	if err == nil || !strings.Contains(out, "rate limited, retry after 7s") || !strings.Contains(out, "429") {
		t.Errorf("err=%v out=%s", err, out)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3", calls)
	}
}

func TestMetricsRightsize_DaysClampedToServerMax(t *testing.T) {
	reqs, _, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1alpha/projects/proj-1" {
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"id": "proj-uuid"}})
			return
		}
		writeJSON(w, 200, map[string]any{"rows": []any{}, "more": false})
	})
	for _, d := range []string{"31", "90"} {
		if out, err := executeCobra([]string{"metrics", "rightsize", "--project", "proj-1", "--days", d}); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		w := windowDays(t, (*reqs)[len(*reqs)-1].Query.Get("from"))
		if w+5*time.Second > 31*24*time.Hour {
			t.Errorf("--days %s: window %v exceeds 31 days", d, w)
		}
	}
}
