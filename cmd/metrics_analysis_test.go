package cmd

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func fp(f float64) *float64 { return &f }

func series(vals ...*float64) []trendPoint {
	pts := make([]trendPoint, len(vals))
	for i, v := range vals {
		pts[i] = trendPoint{Day: "2026-12-" + string(rune('0'+(i+1)/10)) + string(rune('0'+(i+1)%10)), Value: v}
	}
	return pts
}

func nums(v ...float64) []*float64 {
	out := make([]*float64, len(v))
	for i := range v {
		out[i] = fp(v[i])
	}
	return out
}

func TestAnalyzeTrend_StepUp(t *testing.T) {
	r := analyzeTrend("duration", "metrics/jobs", series(nums(10, 10, 10, 10, 20, 20, 20, 20)...))
	if r.Direction != "up" || r.MovedOn != "2026-12-05" {
		t.Fatalf("got %s moved_on %s", r.Direction, r.MovedOn)
	}
	if r.PctChange == nil || *r.PctChange != 100 || *r.BeforeAvg != 10 || *r.AfterAvg != 20 {
		t.Fatalf("unexpected numbers: %+v", r)
	}
}

func TestAnalyzeTrend_StepDown(t *testing.T) {
	r := analyzeTrend("duration", "metrics/jobs", series(nums(20, 20, 20, 10, 10, 10)...))
	if r.Direction != "down" || r.MovedOn != "2026-12-04" || *r.PctChange != -50 {
		t.Fatalf("got %+v", r)
	}
}

func TestAnalyzeTrend_FlatUnderThreshold(t *testing.T) {
	r := analyzeTrend("cpu", "metrics/jobs", series(nums(10, 10, 10, 10.5, 10.5, 10.5)...))
	if r.Direction != "flat" {
		t.Fatalf("5%% change must be flat, got %s", r.Direction)
	}
	r = analyzeTrend("cpu", "metrics/jobs", series(nums(5, 5, 5, 5, 5)...))
	if r.Direction != "flat" || *r.PctChange != 0 {
		t.Fatalf("constant series: %+v", r)
	}
}

func TestAnalyzeTrend_TenPercentIsNotFlat(t *testing.T) {
	r := analyzeTrend("cpu", "metrics/jobs", series(nums(10, 10, 11, 11)...))
	if r.Direction != "up" {
		t.Fatalf("exactly 10%% should count as up, got %s", r.Direction)
	}
}

func TestAnalyzeTrend_TooFewPoints(t *testing.T) {
	r := analyzeTrend("duration", "metrics/jobs", series(nums(1, 2, 3)...))
	if r.Verdict != "not enough data" || r.Points != 3 {
		t.Fatalf("got %+v", r)
	}
}

func TestAnalyzeTrend_NullsSkipped(t *testing.T) {
	// 3 real values among nulls is still too few; 4 is enough.
	r := analyzeTrend("duration", "metrics/jobs", series(fp(1), nil, fp(1), nil, fp(2)))
	if r.Verdict != "not enough data" || r.Points != 3 {
		t.Fatalf("nulls must not count as points: %+v", r)
	}
	r = analyzeTrend("duration", "metrics/jobs", series(fp(10), nil, fp(10), fp(10), nil, fp(20), fp(20)))
	if r.Points != 5 || r.Direction != "up" || r.MovedOn != "2026-12-06" {
		t.Fatalf("got %+v", r)
	}
}

func TestAnalyzeTrend_ZeroBaseline(t *testing.T) {
	r := analyzeTrend("failures", "metrics/jobs", series(nums(0, 0, 0.5, 0.5)...))
	if r.PctChange != nil {
		t.Fatalf("pct_change must be null for a zero baseline, got %v", *r.PctChange)
	}
	if r.Direction != "up" {
		t.Fatalf("zero to positive is up, got %s", r.Direction)
	}
	r = analyzeTrend("failures", "metrics/jobs", series(nums(0, 0, 0, 0)...))
	if r.Direction != "flat" || r.PctChange != nil {
		t.Fatalf("all zero: %+v", r)
	}
}

func TestClassifyRightsize(t *testing.T) {
	cases := []struct {
		name               string
		runs               int
		cpuMax, cpuMed, mm float64
		want               string
	}{
		{"oversized", 10, 20, 10, 0.2, "oversized"},
		{"cpu bound", 10, 99, 95, 0.5, "cpu_bound"},
		{"ok", 10, 60, 50, 0.6, "ok"},
		{"too few runs", 4, 5, 5, 0.1, "too_few_runs"},
		{"exactly five runs counts", 5, 5, 5, 0.1, "oversized"},
		{"cpu exactly 30 not oversized", 10, 30, 20, 0.2, "ok"},
		{"mem exactly 0.40 not oversized", 10, 20, 10, 0.40, "ok"},
		{"cpu 29.99 mem 0.39 oversized", 10, 29.99, 10, 0.39, "oversized"},
		{"median exactly 90 not cpu bound", 10, 95, 90, 0.5, "ok"},
		{"median 90.01 cpu bound", 10, 95, 90.01, 0.5, "cpu_bound"},
		{"low cpu but memory heavy is ok", 10, 20, 10, 0.8, "ok"},
		{"mem 0.89 not bound", 10, 60, 50, 0.89, "ok"},
		{"mem 0.90 bound", 10, 60, 50, 0.90, "mem_bound"},
		{"mem bound beats nothing else low cpu", 10, 20, 10, 0.95, "mem_bound"},
		{"cpu and mem bound", 10, 99, 95, 0.95, "cpu_mem_bound"},
		{"mem 0.90 with too few runs", 4, 60, 50, 0.95, "too_few_runs"},
	}
	for _, c := range cases {
		if got := classifyRightsize(c.runs, c.cpuMax, c.cpuMed, c.mm); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestSuggestType(t *testing.T) {
	cat := map[string]machineSpec{
		"x1-standard-2": {Ncpu: 2}, "x1-standard-4": {Ncpu: 4}, "x1-standard-8": {Ncpu: 8},
		"e1-standard-2": {Ncpu: 2},
		"c1-standard-4": {Ncpu: 4},
		"weird":         {Ncpu: 4},
		"x1-large":      {Ncpu: 4},
		"a1-standard-3": {Ncpu: 3},
	}
	chk := func(mt string, down bool, want string, wantSeen bool) {
		t.Helper()
		got, seen := suggestType(mt, down, cat)
		if got != want || seen != wantSeen {
			t.Errorf("suggestType(%s, down=%v) = %q,%v want %q,%v", mt, down, got, seen, want, wantSeen)
		}
	}
	chk("x1-standard-4", true, "x1-standard-2", true)
	chk("x1-standard-4", false, "x1-standard-8", true)
	chk("x1-standard-8", false, "x1-standard-16", false) // nothing bigger observed: derived
	chk("x1-standard-2", true, "x1-standard-1", false)   // nothing smaller observed: derived
	chk("z1-standard-1", true, "", false)                // cannot halve 1
	chk("c1-standard-4", true, "c1-standard-2", false)   // not observed: derived
	chk("c1-standard-4", false, "c1-standard-8", false)
	chk("e1-standard-2", true, "e1-standard-1", false)
	chk("weird", true, "", false)         // no dash
	chk("x1-large", true, "", false)      // non-numeric suffix
	chk("a1-standard-3", true, "", false) // odd, cannot halve
}

func TestSuggestType_OtherFamilyNotUsed(t *testing.T) {
	cat := map[string]machineSpec{"x1-standard-4": {Ncpu: 4}, "e1-standard-2": {Ncpu: 2}}
	got, seen := suggestType("x1-standard-4", true, cat)
	if got != "x1-standard-2" || seen {
		t.Fatalf("must derive within the family, got %q seen=%v", got, seen)
	}
}

func jr(job, mt string, ncpu float64, start string, cpu, mem float64) apiJobRow {
	return apiJobRow{JobName: job, MachineType: mt, Ncpu: ncpu, StartedAt: start, CPUP95: cpu, MemMaxRatio: mem, DurationS: 100}
}

func TestRightsizeRows(t *testing.T) {
	var rows []apiJobRow
	for i := 0; i < 6; i++ {
		d := "2026-12-0" + string(rune('1'+i))
		rows = append(rows, jr("small-use", "x1-standard-4", 4, d, 10, 0.1))
		rows = append(rows, jr("busy", "x1-standard-2", 2, d, 97, 0.5))
		rows = append(rows, jr("fine", "x1-standard-2", 2, d, 50, 0.5))
	}
	rows = append(rows, jr("rare", "x1-standard-4", 4, "2026-12-01", 1, 0.01))
	rows = append(rows, jr("noresources", "x1-standard-4", 0, "2026-12-01", 0, 0))
	out, skipped := rightsizeRows(rows, 20)
	if skipped != 1 || len(out) != 3 {
		t.Fatalf("skipped=%d rows=%d: %+v", skipped, len(out), out)
	}
	by := map[string]rightsizeRow{}
	for _, r := range out {
		by[r.JobName] = r
	}
	if r := by["small-use"]; r.Verdict != "one size down" || r.Suggest != "x1-standard-2" || !r.SuggestSeen {
		t.Errorf("small-use: %+v", r)
	}
	if r := by["busy"]; r.Verdict != "one size up" || r.Suggest != "x1-standard-4" || !r.SuggestSeen {
		t.Errorf("busy: %+v", r)
	}
	if r := by["fine"]; r.Verdict != "ok" || r.Suggest != "" {
		t.Errorf("fine: %+v", r)
	}
	if got := rightsizeVerdict(out); got != "1 job could run one size down, 1 is CPU-bound" {
		t.Errorf("verdict: %q", got)
	}
}

func TestRightsizeRows_KeepsMostRecentRuns(t *testing.T) {
	var rows []apiJobRow
	// 5 old busy runs, 5 recent idle runs; only the 5 most recent are judged.
	for i := 0; i < 5; i++ {
		rows = append(rows, jr("j", "x1-standard-4", 4, "2026-11-0"+string(rune('1'+i)), 99, 0.9))
		rows = append(rows, jr("j", "x1-standard-4", 4, "2026-12-0"+string(rune('1'+i)), 5, 0.05))
	}
	out, _ := rightsizeRows(rows, 5)
	if len(out) != 1 || out[0].Runs != 5 || out[0].Verdict != "one size down" {
		t.Fatalf("got %+v", out)
	}
}

func TestRightsizeVerdict_None(t *testing.T) {
	if got := rightsizeVerdict([]rightsizeRow{{Verdict: "ok"}}); got != "no right-sizing candidates" {
		t.Fatal(got)
	}
	if got := rightsizeVerdict([]rightsizeRow{{Verdict: "one size down"}, {Verdict: "one size down"}}); got != "2 jobs could run one size down" {
		t.Fatal(got)
	}
}

func TestMatchCommandsPairwise(t *testing.T) {
	cur := []apiCommand{
		{Idx: 0, Text: "checkout", DurationMs: 1000},
		{Idx: 1, Text: "make test", DurationMs: 200000},
		{Idx: 2, Text: "renamed now", DurationMs: 5000},
		{Idx: 3, Text: "only here", DurationMs: 9000},
	}
	ref := []apiCommand{
		{Idx: 0, Text: "checkout", DurationMs: 1500},
		{Idx: 1, Text: "make test", DurationMs: 70000},
		{Idx: 2, Text: "renamed before", DurationMs: 4000},
	}
	d := matchCommandsPairwise(cur, ref)
	if len(d) != 3 {
		t.Fatalf("expected 3 matches (4th has no counterpart), got %+v", d)
	}
	if d[1].Text != "make test" || d[1].DeltaS != 130 {
		t.Errorf("text match: %+v", d[1])
	}
	if d[2].Text != "renamed now" || d[2].DeltaS != 1 {
		t.Errorf("idx fallback: %+v", d[2])
	}
	top := topMovers(d, 2)
	if len(top) != 2 || top[0].Text != "make test" || top[1].Text != "checkout" && top[1].Text != "renamed now" {
		t.Errorf("top movers: %+v", top)
	}
}

func TestMatchCommandsPairwise_DuplicateTextUsedOnce(t *testing.T) {
	cur := []apiCommand{{Idx: 0, Text: "x", DurationMs: 1000}, {Idx: 1, Text: "x", DurationMs: 3000}}
	ref := []apiCommand{{Idx: 0, Text: "x", DurationMs: 2000}, {Idx: 1, Text: "x", DurationMs: 4000}}
	d := matchCommandsPairwise(cur, ref)
	if len(d) != 2 || d[0].DeltaS != -1 || d[1].DeltaS != -1 {
		t.Fatalf("got %+v", d)
	}
}

func TestMatchCommandsBaseline_And_Verdict(t *testing.T) {
	cur := []apiCommand{{Text: "bundle exec rspec", DurationMs: 400000}, {Text: "new step", DurationMs: 1000}}
	d := matchCommandsBaseline(cur, map[string]float64{"bundle exec rspec": 270000})
	if len(d) != 1 || d[0].DeltaS != 130 {
		t.Fatalf("got %+v", d)
	}
	deltas := diffSides(compareSide{DurationS: 138}, compareSide{DurationS: 100})
	if deltas.DurationPct == nil || *deltas.DurationPct != 38 {
		t.Fatalf("pct: %+v", deltas)
	}
	v := compareVerdict(deltas, "median of 20 runs", d)
	if v != "duration +38% vs median of 20 runs; 'bundle exec rspec' +2m10s" {
		t.Fatalf("verdict: %q", v)
	}
}

func TestDiffSides_NoBaselineDurationAndNilResources(t *testing.T) {
	d := diffSides(compareSide{DurationS: 10}, compareSide{DurationS: 0})
	if d.DurationPct != nil || d.CPUP95Pts != nil || d.DurationS != 10 {
		t.Fatalf("got %+v", d)
	}
	d = diffSides(compareSide{DurationS: 10, CPUP95: fp(50), MemPeakPct: fp(20)}, compareSide{DurationS: 20, CPUP95: fp(40), MemPeakPct: fp(30)})
	if *d.CPUP95Pts != 10 || *d.MemPeakPts != -10 || *d.DurationPct != -50 {
		t.Fatalf("got %+v", d)
	}
}

func TestTruncRunes(t *testing.T) {
	long := strings.Repeat("é", 200)
	got := truncRunes(long, 80)
	if utf8.RuneCountInString(got) != 80 || !strings.HasSuffix(got, "...") {
		t.Fatalf("got %d runes: %q", utf8.RuneCountInString(got), got)
	}
	if got := truncRunes("short  one\n", 80); got != "short one" {
		t.Fatalf("whitespace collapse: %q", got)
	}
	exact := strings.Repeat("a", 80)
	if truncRunes(exact, 80) != exact {
		t.Fatal("exactly 80 must not be cut")
	}
}

func TestSummarizeJob(t *testing.T) {
	j := apiJob{JobName: "t", DurationS: 100, Resources: &apiJobResources{
		Ncpu: 4, CPUCoreS: 100, CPUP95: 55.555, MemMaxRatio: 0.4567, MemMaxBytes: 2 * mib,
		DiskReadBytes: mib, DiskWriteBytes: mib, RxBytes: mib,
	}}
	s := summarizeJob(j)
	if *s.CPUAvg != 25 || *s.CPUP95 != 55.56 || *s.MemPeakPct != 45.67 || *s.MemMaxMiB != 2 || *s.DiskMiB != 2 || *s.NetMiB != 1 {
		t.Fatalf("got %+v", s)
	}
	if s := summarizeJob(apiJob{JobName: "x", DurationS: 5}); s.CPUP95 != nil || s.CPUAvg != nil {
		t.Fatalf("no resources must leave fields nil: %+v", s)
	}
}

func TestJobVerdict(t *testing.T) {
	m := apiJobMetrics{State: "finished", Commands: []apiCommand{
		{Text: "checkout", DurationMs: 1000, MemMaxBytes: 10 * mib},
		{Text: "make test", DurationMs: 9000, MemMaxBytes: 500 * mib},
	}}
	v := jobVerdict(m)
	if !strings.Contains(v, "'make test' took 9s (90% of command time)") || !strings.Contains(v, "peak memory 500 MiB") {
		t.Fatalf("got %q", v)
	}
	m.State = "running"
	if !strings.HasPrefix(jobVerdict(m), "running") {
		t.Fatal("running prefix missing")
	}
	if jobVerdict(apiJobMetrics{}) != "no command data" {
		t.Fatal("empty")
	}
}

func TestCompactCommandsTruncatesAndLimits(t *testing.T) {
	cmds := []apiCommand{{Text: strings.Repeat("x", 300), DurationMs: 1234.567}, {Text: "b"}, {Text: "c"}}
	out := compactCommands(cmds, 2)
	if len(out) != 2 || utf8.RuneCountInString(out[0].Text) != 80 || out[0].DurationS != 1.23 {
		t.Fatalf("got %+v", out)
	}
}

func TestFmtDur(t *testing.T) {
	cases := map[float64]string{41: "41s", 80: "1m20s", 12600: "3.5h", 130: "2m10s"}
	for in, want := range cases {
		if got := fmtDurS(in); got != want {
			t.Errorf("fmtDurS(%v)=%s want %s", in, got, want)
		}
	}
	if fmtDeltaS(-41) != "-41s" || fmtDeltaS(130) != "+2m10s" {
		t.Error("fmtDeltaS")
	}
}

func TestRightsizeRows_MemoryVerdicts(t *testing.T) {
	var rows []apiJobRow
	for i := 0; i < 5; i++ {
		d := "2026-12-0" + string(rune('1'+i))
		rows = append(rows, jr("mem", "m1-standard-4", 4, d, 20, 0.95))
		rows = append(rows, jr("both", "m1-standard-4", 4, d, 99, 0.92))
		rows = append(rows, jr("edge", "m1-standard-4", 4, d, 20, 0.89))
	}
	out, _ := rightsizeRows(rows, 20)
	by := map[string]rightsizeRow{}
	for _, r := range out {
		by[r.JobName] = r
	}
	if by["mem"].Verdict != "memory-bound, one size up" || by["mem"].Suggest != "m1-standard-8" {
		t.Errorf("mem: %+v", by["mem"])
	}
	if by["both"].Verdict != "cpu and memory bound, one size up" {
		t.Errorf("both: %+v", by["both"])
	}
	if by["edge"].Verdict != "ok" {
		t.Errorf("0.89 must not trigger: %+v", by["edge"])
	}
	if got := rightsizeVerdict(out); got != "1 is memory-bound, 1 is CPU and memory bound" {
		t.Errorf("verdict %q", got)
	}
}

func TestErrorTextBounded(t *testing.T) {
	if got := errorText(404, []byte("<!DOCTYPE html><html>...</html>")); !strings.Contains(got, "not found") || strings.Contains(got, "<") {
		t.Errorf("HTML 404 must become a hint, got %q", got)
	}
	if got := errorText(502, []byte("<html>bad gateway</html>")); strings.Contains(got, "<") {
		t.Errorf("HTML must not be echoed, got %q", got)
	}
	if got := errorText(422, []byte("query too broad: add job_name")); got != "query too broad: add job_name" {
		t.Errorf("plain messages pass through, got %q", got)
	}
	if got := errorText(400, []byte(strings.Repeat("x", 1000))); len([]rune(got)) > maxErrorText {
		t.Errorf("long bodies are cut, got %d runes", len([]rune(got)))
	}
}
