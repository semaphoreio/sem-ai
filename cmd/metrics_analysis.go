package cmd

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Pure helpers behind the `metrics` commands. Nothing here touches the network,
// so everything is unit tested directly.

const metricsTextLimit = 80

// round2 rounds to two decimals.
func round2(f float64) float64 { return math.Round(f*100) / 100 }

func ptr2(f float64) *float64 {
	r := round2(f)
	return &r
}

// truncRunes shortens s to at most n runes, ending in "..." when it was cut.
func truncRunes(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) <= n {
		return string(r)
	}
	if n <= 3 {
		return string(r[:n])
	}
	return string(r[:n-3]) + "..."
}

// fmtDurS renders seconds as "41s", "1m20s" or "3.5h".
func fmtDurS(s float64) string {
	if s < 0 {
		return "-" + fmtDurS(-s)
	}
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", int(math.Round(s)))
	case s < 3600:
		total := int(math.Round(s))
		return fmt.Sprintf("%dm%ds", total/60, total%60)
	default:
		return fmt.Sprintf("%.1fh", s/3600)
	}
}

// fmtDeltaS renders a signed duration delta such as "+2m10s".
func fmtDeltaS(s float64) string {
	if s < 0 {
		return "-" + fmtDurS(-s)
	}
	return "+" + fmtDurS(s)
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]float64(nil), v...)
	sort.Float64s(c)
	n := len(c)
	if n%2 == 1 {
		return c[n/2]
	}
	return (c[n/2-1] + c[n/2]) / 2
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

func maxOf(v []float64) float64 {
	m := math.Inf(-1)
	for _, x := range v {
		if x > m {
			m = x
		}
	}
	if math.IsInf(m, -1) {
		return 0
	}
	return m
}

// ---- API shapes ----

type apiJobResources struct {
	Commands       int     `json:"commands"`
	Samples        int     `json:"samples"`
	Ncpu           float64 `json:"ncpu"`
	MemTotalBytes  float64 `json:"mem_total_bytes"`
	CPUP50         float64 `json:"cpu_p50"`
	CPUP95         float64 `json:"cpu_p95"`
	CPUMax         float64 `json:"cpu_max"`
	CPUCoreS       float64 `json:"cpu_core_s"`
	MemMaxBytes    float64 `json:"mem_max_bytes"`
	MemMaxRatio    float64 `json:"mem_max_ratio"`
	DiskReadBytes  float64 `json:"disk_read_bytes"`
	DiskWriteBytes float64 `json:"disk_write_bytes"`
	RxBytes        float64 `json:"rx_bytes"`
	TxBytes        float64 `json:"tx_bytes"`
}

type apiJob struct {
	ProjectID   string           `json:"project_id"`
	PipelineID  string           `json:"pipeline_id"`
	BranchName  string           `json:"branch_name"`
	JobName     string           `json:"job_name"`
	MachineType string           `json:"machine_type"`
	Result      string           `json:"result"`
	StartedAt   string           `json:"started_at"`
	FinishedAt  string           `json:"finished_at"`
	DurationS   float64          `json:"duration_s"`
	Partial     bool             `json:"partial"`
	Resources   *apiJobResources `json:"resources"`
}

type apiCommand struct {
	Idx            int     `json:"idx"`
	Text           string  `json:"text"`
	ExitCode       int     `json:"exit_code"`
	DurationMs     float64 `json:"duration_ms"`
	Partial        bool    `json:"partial"`
	CPUAvg         float64 `json:"cpu_avg"`
	CPUP95         float64 `json:"cpu_p95"`
	MemMaxBytes    float64 `json:"mem_max_bytes"`
	DiskReadBytes  float64 `json:"disk_read_bytes"`
	DiskWriteBytes float64 `json:"disk_write_bytes"`
	RxBytes        float64 `json:"rx_bytes"`
	TxBytes        float64 `json:"tx_bytes"`
}

type apiJobMetrics struct {
	JobID         string       `json:"job_id"`
	State         string       `json:"state"`
	Job           apiJob       `json:"job"`
	Commands      []apiCommand `json:"commands"`
	CommandsTotal int          `json:"commands_total"`
}

// apiJobRow is one row of metrics/jobs (group_by=none) and metrics/pipelines.
type apiJobRow struct {
	JobID         string  `json:"job_id"`
	JobName       string  `json:"job_name"`
	BranchName    string  `json:"branch_name"`
	MachineType   string  `json:"machine_type"`
	Result        string  `json:"result"`
	StartedAt     string  `json:"started_at"`
	DurationS     float64 `json:"duration_s"`
	Ncpu          float64 `json:"ncpu"`
	MemTotalBytes float64 `json:"mem_total_bytes"`
	CPUP95        float64 `json:"cpu_p95"`
	MemMaxRatio   float64 `json:"mem_max_ratio"`
}

// ---- job summary ----

type jobSummary struct {
	Name       string   `json:"name"`
	Machine    string   `json:"machine"`
	Branch     string   `json:"branch"`
	Result     string   `json:"result"`
	DurationS  float64  `json:"duration_s"`
	Partial    bool     `json:"partial,omitempty"`
	CPUP95     *float64 `json:"cpu_p95,omitempty"`
	CPUAvg     *float64 `json:"cpu_avg,omitempty"`
	MemPeakPct *float64 `json:"mem_peak_pct,omitempty"`
	MemMaxMiB  *float64 `json:"mem_max_mib,omitempty"`
	DiskMiB    *float64 `json:"disk_mib,omitempty"`
	NetMiB     *float64 `json:"net_mib,omitempty"`
}

const mib = 1 << 20

func summarizeJob(j apiJob) jobSummary {
	s := jobSummary{
		Name: j.JobName, Machine: j.MachineType, Branch: j.BranchName,
		Result: j.Result, DurationS: round2(j.DurationS), Partial: j.Partial,
	}
	r := j.Resources
	if r == nil {
		return s
	}
	s.CPUP95 = ptr2(r.CPUP95)
	if r.Ncpu > 0 && j.DurationS > 0 {
		s.CPUAvg = ptr2(r.CPUCoreS / (r.Ncpu * j.DurationS) * 100)
	}
	s.MemPeakPct = ptr2(r.MemMaxRatio * 100)
	s.MemMaxMiB = ptr2(r.MemMaxBytes / mib)
	s.DiskMiB = ptr2((r.DiskReadBytes + r.DiskWriteBytes) / mib)
	s.NetMiB = ptr2((r.RxBytes + r.TxBytes) / mib)
	return s
}

type compactCommand struct {
	Idx       int     `json:"idx"`
	Text      string  `json:"text"`
	DurationS float64 `json:"duration_s"`
	ExitCode  int     `json:"exit_code"`
	CPUP95    float64 `json:"cpu_p95"`
	MemMiB    float64 `json:"mem_mib"`
}

func compactCommands(cmds []apiCommand, top int) []compactCommand {
	if top > 0 && len(cmds) > top {
		cmds = cmds[:top]
	}
	out := make([]compactCommand, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, compactCommand{
			Idx: c.Idx, Text: truncRunes(c.Text, metricsTextLimit),
			DurationS: round2(c.DurationMs / 1000), ExitCode: c.ExitCode,
			CPUP95: round2(c.CPUP95), MemMiB: round2(c.MemMaxBytes / mib),
		})
	}
	return out
}

// jobVerdict names the command that dominated time and the one that used the
// most memory, over all commands returned by the API.
func jobVerdict(m apiJobMetrics) string {
	prefix := ""
	if m.State == "running" {
		prefix = "running, numbers so far: "
	}
	if len(m.Commands) == 0 {
		return prefix + "no command data"
	}
	slow, mem := m.Commands[0], m.Commands[0]
	totalMs := 0.0
	for _, c := range m.Commands {
		totalMs += c.DurationMs
		if c.DurationMs > slow.DurationMs {
			slow = c
		}
		if c.MemMaxBytes > mem.MemMaxBytes {
			mem = c
		}
	}
	v := fmt.Sprintf("'%s' took %s", truncRunes(slow.Text, 40), fmtDurS(slow.DurationMs/1000))
	if totalMs > 0 {
		v += fmt.Sprintf(" (%.0f%% of command time)", slow.DurationMs/totalMs*100)
	}
	if mem.MemMaxBytes > 0 {
		v += fmt.Sprintf("; peak memory %.0f MiB in '%s'", mem.MemMaxBytes/mib, truncRunes(mem.Text, 40))
	}
	return prefix + v
}

// ---- compare ----

type commandDelta struct {
	Text   string  `json:"text"`
	NowS   float64 `json:"now_s"`
	BaseS  float64 `json:"base_s"`
	DeltaS float64 `json:"delta_s"`
}

// matchCommandsPairwise pairs each command in cur with one in ref: first by
// identical text (each ref command used once), else by identical idx.
func matchCommandsPairwise(cur, ref []apiCommand) []commandDelta {
	used := make([]bool, len(ref))
	var out []commandDelta
	for _, c := range cur {
		match := -1
		for i, r := range ref {
			if !used[i] && r.Text == c.Text {
				match = i
				break
			}
		}
		if match < 0 {
			for i, r := range ref {
				if !used[i] && r.Idx == c.Idx {
					match = i
					break
				}
			}
		}
		if match < 0 {
			continue
		}
		used[match] = true
		out = append(out, commandDelta{
			Text: truncRunes(c.Text, metricsTextLimit),
			NowS: round2(c.DurationMs / 1000), BaseS: round2(ref[match].DurationMs / 1000),
			DeltaS: round2((c.DurationMs - ref[match].DurationMs) / 1000),
		})
	}
	return out
}

// matchCommandsBaseline compares cur against a text -> p50 duration (ms) map.
func matchCommandsBaseline(cur []apiCommand, baseMs map[string]float64) []commandDelta {
	var out []commandDelta
	for _, c := range cur {
		b, ok := baseMs[c.Text]
		if !ok {
			continue
		}
		out = append(out, commandDelta{
			Text: truncRunes(c.Text, metricsTextLimit),
			NowS: round2(c.DurationMs / 1000), BaseS: round2(b / 1000),
			DeltaS: round2((c.DurationMs - b) / 1000),
		})
	}
	return out
}

// topMovers returns the n deltas with the largest absolute change.
func topMovers(d []commandDelta, n int) []commandDelta {
	c := append([]commandDelta(nil), d...)
	sort.SliceStable(c, func(i, j int) bool { return math.Abs(c[i].DeltaS) > math.Abs(c[j].DeltaS) })
	if len(c) > n {
		c = c[:n]
	}
	return c
}

type compareSide struct {
	DurationS  float64  `json:"duration_s"`
	CPUP95     *float64 `json:"cpu_p95,omitempty"`
	MemPeakPct *float64 `json:"mem_peak_pct,omitempty"`
}

type compareDeltas struct {
	DurationS   float64  `json:"duration_s"`
	DurationPct *float64 `json:"duration_pct,omitempty"`
	CPUP95Pts   *float64 `json:"cpu_p95_pts,omitempty"`
	MemPeakPts  *float64 `json:"mem_peak_pts,omitempty"`
}

func diffSides(now, base compareSide) compareDeltas {
	d := compareDeltas{DurationS: round2(now.DurationS - base.DurationS)}
	if base.DurationS > 0 {
		d.DurationPct = ptr2((now.DurationS - base.DurationS) / base.DurationS * 100)
	}
	if now.CPUP95 != nil && base.CPUP95 != nil {
		d.CPUP95Pts = ptr2(*now.CPUP95 - *base.CPUP95)
	}
	if now.MemPeakPct != nil && base.MemPeakPct != nil {
		d.MemPeakPts = ptr2(*now.MemPeakPct - *base.MemPeakPct)
	}
	return d
}

func compareVerdict(d compareDeltas, against string, movers []commandDelta) string {
	v := "duration " + fmtDeltaS(d.DurationS)
	if d.DurationPct != nil {
		v = fmt.Sprintf("duration %+.0f%%", *d.DurationPct)
	}
	v += " vs " + against
	for _, m := range movers {
		if m.DeltaS == 0 {
			continue
		}
		v += fmt.Sprintf("; '%s' %s", truncRunes(m.Text, 40), fmtDeltaS(m.DeltaS))
		break
	}
	return v
}

// ---- trend ----

type trendPoint struct {
	Day   string   `json:"day"`
	Value *float64 `json:"value"`
}

type trendResult struct {
	Metric    string       `json:"metric"`
	Source    string       `json:"source"`
	Points    int          `json:"points"`
	Direction string       `json:"direction"`
	PctChange *float64     `json:"pct_change"`
	MovedOn   string       `json:"moved_on,omitempty"`
	BeforeAvg *float64     `json:"before_avg,omitempty"`
	AfterAvg  *float64     `json:"after_avg,omitempty"`
	Note      string       `json:"note,omitempty"`
	Verdict   string       `json:"verdict"`
	Series    []trendPoint `json:"series,omitempty"`
}

// analyzeTrend finds the single split of the series that maximizes the change
// in mean and reports it. Points with a null value are ignored; fewer than 4
// usable points is not enough data.
func analyzeTrend(metric, source string, pts []trendPoint) trendResult {
	var days []string
	var vals []float64
	for _, p := range pts {
		if p.Value != nil {
			days = append(days, p.Day)
			vals = append(vals, *p.Value)
		}
	}
	res := trendResult{Metric: metric, Source: source, Points: len(vals)}
	n := len(vals)
	if n < 4 {
		res.Direction = "unknown"
		res.Verdict = "not enough data"
		return res
	}
	bestK, bestDiff := 2, -1.0
	for k := 2; k <= n-2; k++ {
		d := math.Abs(mean(vals[k:]) - mean(vals[:k]))
		if d > bestDiff {
			bestK, bestDiff = k, d
		}
	}
	before, after := mean(vals[:bestK]), mean(vals[bestK:])
	res.BeforeAvg, res.AfterAvg = ptr2(before), ptr2(after)
	res.MovedOn = days[bestK]
	res.Direction = "flat"
	if before != 0 {
		pct := (after - before) / before * 100
		res.PctChange = ptr2(pct)
		switch {
		case math.Abs(pct) < 10:
		case pct > 0:
			res.Direction = "up"
		default:
			res.Direction = "down"
		}
	} else if after > 0 {
		res.Direction = "up"
	}
	switch res.Direction {
	case "flat":
		res.Verdict = fmt.Sprintf("%s flat over %d points (change under 10%%)", metric, n)
	default:
		change := ""
		if res.PctChange != nil {
			change = fmt.Sprintf(" %.0f%%", math.Abs(*res.PctChange))
		}
		res.Verdict = fmt.Sprintf("%s %s%s since %s (%v -> %v)", metric, res.Direction, change,
			res.MovedOn, *res.BeforeAvg, *res.AfterAvg)
	}
	return res
}

// ---- rightsize ----

type machineSpec struct {
	Ncpu   float64
	MemTot float64
}

const (
	cpuLowP95Max     = 30.0
	memLowRatioMax   = 0.40
	cpuBoundMedian   = 90.0
	memBoundRatio    = 0.90
	rightsizeMinRuns = 5
)

// classifyRightsize applies the sizing rules. Boundaries are exclusive: a job
// at exactly 30 / 0.40 / 90 is not flagged. Memory at or above 0.90 is the one
// inclusive bound: a job that close to its limit risks being killed.
func classifyRightsize(runs int, cpuP95Max, cpuP95Median, memRatioMax float64) string {
	switch {
	case runs < rightsizeMinRuns:
		return "too_few_runs"
	case memRatioMax >= memBoundRatio && cpuP95Median > cpuBoundMedian:
		return "cpu_mem_bound"
	case memRatioMax >= memBoundRatio:
		return "mem_bound"
	case cpuP95Max < cpuLowP95Max && memRatioMax < memLowRatioMax:
		return "oversized"
	case cpuP95Median > cpuBoundMedian:
		return "cpu_bound"
	default:
		return "ok"
	}
}

// splitMachineType splits "x1-standard-4" into ("x1-standard", "4").
func splitMachineType(mt string) (family, suffix string, ok bool) {
	i := strings.LastIndex(mt, "-")
	if i <= 0 || i == len(mt)-1 {
		return "", "", false
	}
	return mt[:i], mt[i+1:], true
}

// suggestType picks the next smaller (down) or bigger (up) machine type of the
// same family: an observed one when there is one, else a derived name from
// halving/doubling the numeric suffix. seen reports which. Empty when no
// suggestion is possible.
func suggestType(mt string, down bool, catalog map[string]machineSpec) (name string, seen bool) {
	family, suffix, ok := splitMachineType(mt)
	if !ok {
		return "", false
	}
	cur, have := catalog[mt]
	if have && cur.Ncpu > 0 {
		best := ""
		for cand, spec := range catalog {
			f, _, cok := splitMachineType(cand)
			if !cok || f != family || spec.Ncpu <= 0 {
				continue
			}
			if down && spec.Ncpu >= cur.Ncpu || !down && spec.Ncpu <= cur.Ncpu {
				continue
			}
			if best == "" {
				best = cand
				continue
			}
			b := catalog[best]
			closer := (down && spec.Ncpu > b.Ncpu) || (!down && spec.Ncpu < b.Ncpu)
			if closer || (spec.Ncpu == b.Ncpu && cand < best) {
				best = cand
			}
		}
		if best != "" {
			return best, true
		}
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n <= 0 {
		return "", false
	}
	if down {
		if n < 2 || n%2 != 0 {
			return "", false
		}
		return fmt.Sprintf("%s-%d", family, n/2), false
	}
	return fmt.Sprintf("%s-%d", family, n*2), false
}

type rightsizeRow struct {
	JobName       string  `json:"job_name"`
	MachineType   string  `json:"machine_type"`
	Runs          int     `json:"runs"`
	CPUP95Max     float64 `json:"cpu_p95_max"`
	CPUP95Median  float64 `json:"cpu_p95_median"`
	MemPeakMaxPct float64 `json:"mem_peak_max_pct"`
	Verdict       string  `json:"verdict"`
	Suggest       string  `json:"suggest,omitempty"`
	SuggestSeen   bool    `json:"suggest_seen"`
}

// rightsizeRows groups rows by (job_name, machine_type), keeps the newest
// perGroup runs of each, and classifies the groups. skipped counts groups with
// too few runs. Rows without resource data (ncpu 0) are ignored.
func rightsizeRows(rows []apiJobRow, perGroup int) (out []rightsizeRow, skipped int) {
	catalog := map[string]machineSpec{}
	type key struct{ job, mt string }
	groups := map[key][]apiJobRow{}
	var order []key
	for _, r := range rows {
		if r.Ncpu <= 0 {
			continue
		}
		if _, ok := catalog[r.MachineType]; !ok {
			catalog[r.MachineType] = machineSpec{Ncpu: r.Ncpu, MemTot: r.MemTotalBytes}
		}
		k := key{r.JobName, r.MachineType}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	for _, k := range order {
		g := groups[k]
		sort.SliceStable(g, func(i, j int) bool { return g[i].StartedAt > g[j].StartedAt })
		if perGroup > 0 && len(g) > perGroup {
			g = g[:perGroup]
		}
		var cpu, mem []float64
		for _, r := range g {
			cpu = append(cpu, r.CPUP95)
			mem = append(mem, r.MemMaxRatio)
		}
		cls := classifyRightsize(len(g), maxOf(cpu), median(cpu), maxOf(mem))
		if cls == "too_few_runs" {
			skipped++
			continue
		}
		row := rightsizeRow{
			JobName: k.job, MachineType: k.mt, Runs: len(g),
			CPUP95Max: round2(maxOf(cpu)), CPUP95Median: round2(median(cpu)),
			MemPeakMaxPct: round2(maxOf(mem) * 100),
		}
		switch cls {
		case "oversized":
			row.Verdict = "one size down"
			row.Suggest, row.SuggestSeen = suggestType(k.mt, true, catalog)
		case "cpu_bound", "mem_bound", "cpu_mem_bound":
			row.Verdict = map[string]string{
				"cpu_bound":     "one size up",
				"mem_bound":     "memory-bound, one size up",
				"cpu_mem_bound": "cpu and memory bound, one size up",
			}[cls]
			row.Suggest, row.SuggestSeen = suggestType(k.mt, false, catalog)
		default:
			row.Verdict = "ok"
		}
		out = append(out, row)
	}
	return out, skipped
}

func rightsizeVerdict(rows []rightsizeRow) string {
	down, cpu, mem, both := 0, 0, 0, 0
	for _, r := range rows {
		switch r.Verdict {
		case "one size down":
			down++
		case "one size up":
			cpu++
		case "memory-bound, one size up":
			mem++
		case "cpu and memory bound, one size up":
			both++
		}
	}
	if down+cpu+mem+both == 0 {
		return "no right-sizing candidates"
	}
	isAre := func(n int) string {
		if n == 1 {
			return "is"
		}
		return "are"
	}
	var parts []string
	if down > 0 {
		noun := "jobs could run"
		if down == 1 {
			noun = "job could run"
		}
		parts = append(parts, fmt.Sprintf("%d %s one size down", down, noun))
	}
	if cpu > 0 {
		parts = append(parts, fmt.Sprintf("%d %s CPU-bound", cpu, isAre(cpu)))
	}
	if mem > 0 {
		parts = append(parts, fmt.Sprintf("%d %s memory-bound", mem, isAre(mem)))
	}
	if both > 0 {
		parts = append(parts, fmt.Sprintf("%d %s CPU and memory bound", both, isAre(both)))
	}
	return strings.Join(parts, ", ")
}

// rightsizeRank orders verdicts: size-up problems first, then size-down, then ok.
func rightsizeRank(v string) int {
	switch v {
	case "cpu and memory bound, one size up":
		return 0
	case "memory-bound, one size up":
		return 1
	case "one size up":
		return 2
	case "one size down":
		return 3
	}
	return 4
}
