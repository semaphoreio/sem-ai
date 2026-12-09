package cmd

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/client"
)

// ---- computeCriticalPath weighted by duration ----

func TestCriticalPath_DurationBeatsBlockCount(t *testing.T) {
	// A 4-block chain of short blocks against a 3-block chain that takes
	// most of the pipeline's time: the time-heavy chain is the bottleneck.
	blocks := []blockTopology{
		{Name: "Q1", Dependencies: []string{}},
		{Name: "Q2", Dependencies: []string{"Q1"}},
		{Name: "Q3", Dependencies: []string{"Q2"}},
		{Name: "Q4", Dependencies: []string{"Q3"}},
		{Name: "Build", Dependencies: []string{}},
		{Name: "Test", Dependencies: []string{"Build"}},
		{Name: "Deploy", Dependencies: []string{"Test"}},
	}
	durations := map[string]int64{"Q1": 10, "Q2": 10, "Q3": 10, "Q4": 10, "Build": 120, "Test": 600, "Deploy": 60}

	got := computeCriticalPath(blocks, durations)
	if want := []string{"Build", "Test", "Deploy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("weighted path = %v, want %v", got, want)
	}
	// Without timings the same graph still ranks by block count.
	if got := computeCriticalPath(blocks, nil); len(got) != 4 || got[0] != "Q1" {
		t.Errorf("unweighted path = %v, want the 4-block Q chain", got)
	}
}

func TestCriticalPath_FanInFollowsSlowestParent(t *testing.T) {
	blocks := []blockTopology{
		{Name: "Lint", Dependencies: []string{}},
		{Name: "Compile", Dependencies: []string{}},
		{Name: "Package", Dependencies: []string{"Lint", "Compile"}},
	}
	got := computeCriticalPath(blocks, map[string]int64{"Lint": 30, "Compile": 300, "Package": 20})
	if want := []string{"Compile", "Package"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fan-in path = %v, want %v", got, want)
	}
}

func TestCriticalPath_FanOutFollowsSlowestChild(t *testing.T) {
	blocks := []blockTopology{
		{Name: "Build", Dependencies: []string{}},
		{Name: "Unit", Dependencies: []string{"Build"}},
		{Name: "E2E", Dependencies: []string{"Build"}},
		{Name: "Docs", Dependencies: []string{"Build"}},
	}
	got := computeCriticalPath(blocks, map[string]int64{"Build": 60, "Unit": 100, "E2E": 900, "Docs": 5})
	if want := []string{"Build", "E2E"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fan-out path = %v, want %v", got, want)
	}
}

func TestCriticalPath_ParallelBlocksPickLongestBlock(t *testing.T) {
	// Every block declares dependencies: [] and runs in parallel: the
	// bottleneck is the single slowest block, depth 1, and that is correct.
	blocks := []blockTopology{
		{Name: "A", Dependencies: []string{}},
		{Name: "B", Dependencies: []string{}},
		{Name: "C", Dependencies: []string{}},
	}
	got := computeCriticalPath(blocks, map[string]int64{"A": 10, "B": 30, "C": 20})
	if want := []string{"B"}; !reflect.DeepEqual(got, want) {
		t.Errorf("parallel path = %v, want %v", got, want)
	}
}

func TestCriticalPath_EqualDurationPrefersMoreBlocks(t *testing.T) {
	blocks := []blockTopology{
		{Name: "Solo", Dependencies: []string{}},
		{Name: "A", Dependencies: []string{}},
		{Name: "B", Dependencies: []string{"A"}},
	}
	// Skipped blocks are 0s: both chains weigh 50.
	got := computeCriticalPath(blocks, map[string]int64{"Solo": 50, "A": 50, "B": 0})
	if want := []string{"A", "B"}; !reflect.DeepEqual(got, want) {
		t.Errorf("tie path = %v, want %v", got, want)
	}
}

func TestCriticalPath_UnknownDependencyAndCycleAreSafe(t *testing.T) {
	// An edge to a block that is not in the pipeline is ignored rather than
	// reported as a phantom block.
	got := computeCriticalPath([]blockTopology{
		{Name: "A", Dependencies: []string{"Ghost"}},
		{Name: "B", Dependencies: []string{"A"}},
	}, nil)
	if want := []string{"A", "B"}; !reflect.DeepEqual(got, want) {
		t.Errorf("path = %v, want %v", got, want)
	}

	// A cycle (only possible from a hand-edited local YAML) terminates.
	done := make(chan []string, 1)
	go func() {
		done <- computeCriticalPath([]blockTopology{
			{Name: "X", Dependencies: []string{"Y"}},
			{Name: "Y", Dependencies: []string{"X"}},
		}, nil)
	}()
	select {
	case p := <-done:
		if len(p) == 0 {
			t.Errorf("cycle path is empty")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("computeCriticalPath did not terminate on a cycle")
	}
}

// ---- parseYAMLDependencies: Semaphore's implicit sequential rule ----

func TestParseYAMLDependencies_NoBlockDeclaresDepsMeansSequential(t *testing.T) {
	deps := parseYAMLDependencies([]byte(`
blocks:
  - name: Build
  - name: Test
  - name: Deploy
`))
	want := map[string][]string{"Build": {}, "Test": {"Build"}, "Deploy": {"Test"}}
	if !reflect.DeepEqual(deps, want) {
		t.Errorf("deps = %v, want %v", deps, want)
	}
}

func TestParseYAMLDependencies_ExplicitDepsStayAsDeclared(t *testing.T) {
	deps := parseYAMLDependencies([]byte(`
blocks:
  - name: Build
    dependencies: []
  - name: Lint
    dependencies: []
  - name: Test
    dependencies: [Build]
`))
	want := map[string][]string{"Build": {}, "Lint": {}, "Test": {"Build"}}
	if !reflect.DeepEqual(deps, want) {
		t.Errorf("deps = %v, want %v", deps, want)
	}
}

// ---- end to end: the reported pipeline shape ----

// reportedPipeline is the shape from the report: a Build -> Test -> Deploy
// chain plus independent blocks, with an independent block first in API
// order (the block the old code returned at depth 1).
func reportedPipeline() map[string]any {
	block := func(name, result string, jobIDs ...string) map[string]any {
		jobs := []map[string]any{}
		for _, id := range jobIDs {
			jobs = append(jobs, map[string]any{"name": name + " job", "job_id": id})
		}
		return map[string]any{"name": name, "state": "done", "result": result, "jobs": jobs}
	}
	return map[string]any{
		"pipeline": map[string]any{"ppl_id": "ppl-1", "yaml_file_name": "semaphore.yml", "working_directory": ".semaphore"},
		"blocks": []map[string]any{
			block("Lint", "passed", "j-lint"),
			block("Build", "passed", "j-build"),
			block("Docs", "passed", "j-docs"),
			block("Test", "passed", "j-test-1", "j-test-2"),
			block("Deploy", "passed", "j-deploy"),
		},
	}
}

func reportedTopology() []map[string]any {
	return []map[string]any{
		{"name": "Lint", "jobs": []string{"Lint job"}, "dependencies": []string{}},
		{"name": "Build", "jobs": []string{"Build job"}, "dependencies": []string{}},
		{"name": "Docs", "jobs": []string{"Docs job"}, "dependencies": []string{}},
		{"name": "Test", "jobs": []string{"Test job"}, "dependencies": []string{"Build"}},
		{"name": "Deploy", "jobs": []string{"Deploy job"}, "dependencies": []string{"Test"}},
	}
}

// reportedJobTimes: create, start, finish in unix seconds.
var reportedJobTimes = map[string][3]int64{
	"j-lint":   {1000, 1010, 1100}, // 100s
	"j-build":  {1000, 1005, 1200}, // 200s
	"j-docs":   {1000, 1001, 1050}, // 50s
	"j-test-1": {1200, 1210, 1500},
	"j-test-2": {1200, 1220, 1700}, // block: 1200..1700 = 500s
	"j-deploy": {1700, 1705, 1800}, // 100s
}

func serveJob(w http.ResponseWriter, id string) bool {
	tt, ok := reportedJobTimes[id]
	if !ok {
		return false
	}
	writeJSON(w, 200, map[string]any{"metadata": map[string]any{
		"id":          id,
		"create_time": tt[0], // numbers here, strings in the duration test below
		"start_time":  tt[1],
		"finish_time": tt[2],
	}})
	return true
}

// emptyCwd runs the test from a directory with no .semaphore/, as in the
// report, so the local-YAML fallback cannot mask the API path.
func emptyCwd(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
}

func TestCriticalPathCmd_ReportedShape_FollowsDescribeTopology(t *testing.T) {
	emptyCwd(t)
	reqs, out, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1alpha/pipelines/ppl-1":
			writeJSON(w, 200, reportedPipeline())
		case r.URL.Path == "/api/v1alpha/pipelines/ppl-1/describe_topology":
			writeJSON(w, 200, reportedTopology())
		case strings.HasPrefix(r.URL.Path, "/api/v1alpha/jobs/") && serveJob(w, strings.TrimPrefix(r.URL.Path, "/api/v1alpha/jobs/")):
		default:
			writeJSON(w, 404, map[string]any{"message": "not found"})
		}
	})

	if err := criticalPathCmd.RunE(criticalPathCmd, []string{"ppl-1"}); err != nil {
		t.Fatalf("critical-path: %v", err)
	}
	var res struct {
		CriticalPath    []string `json:"critical_path"`
		Depth           int      `json:"depth"`
		TotalBlocks     int      `json:"total_blocks"`
		Source          string   `json:"source"`
		WeightedBy      string   `json:"weighted_by"`
		DurationSeconds int64    `json:"duration_seconds"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("parse output: %v\n%s", err, out)
	}
	if want := []string{"Build", "Test", "Deploy"}; !reflect.DeepEqual(res.CriticalPath, want) {
		t.Errorf("critical_path = %v, want %v", res.CriticalPath, want)
	}
	if res.Depth != 3 || res.TotalBlocks != 5 {
		t.Errorf("depth/total = %d/%d, want 3/5", res.Depth, res.TotalBlocks)
	}
	if res.Source != topologySourceDescribe || res.WeightedBy != "duration" {
		t.Errorf("source/weighted_by = %q/%q", res.Source, res.WeightedBy)
	}
	if res.DurationSeconds != 200+500+100 {
		t.Errorf("duration_seconds = %d, want 800", res.DurationSeconds)
	}
	// The broken artifact lookup is gone.
	for _, r := range *reqs {
		if strings.Contains(r.Path, "artifacts") {
			t.Errorf("unexpected artifacts call %s", r.Path)
		}
	}
}

func TestCriticalPathCmd_NoDependencySource_FailsInsteadOfGuessing(t *testing.T) {
	emptyCwd(t)
	_, out, errb := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1alpha/pipelines/ppl-1":
			writeJSON(w, 200, reportedPipeline())
		default:
			writeJSON(w, 404, map[string]any{"message": "not found"})
		}
	})

	if err := criticalPathCmd.RunE(criticalPathCmd, []string{"ppl-1"}); err == nil {
		t.Fatal("expected an error when no dependency source is available")
	}
	if out.Len() != 0 {
		t.Errorf("stdout should be empty, got %s", out)
	}
	if !strings.Contains(errb.String(), "no_dependency_source") {
		t.Errorf("stderr = %s, want no_dependency_source", errb)
	}
}

func TestCriticalPathCmd_LocalYAMLFallbackWhenDescribeTopologyFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".semaphore"), 0o755); err != nil {
		t.Fatal(err)
	}
	yml := "version: v1.0\nblocks:\n  - name: Lint\n    dependencies: []\n  - name: Build\n    dependencies: []\n  - name: Docs\n    dependencies: []\n  - name: Test\n    dependencies: [Build]\n  - name: Deploy\n    dependencies: [Test]\n"
	if err := os.WriteFile(filepath.Join(dir, ".semaphore", "semaphore.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	_, out, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1alpha/pipelines/ppl-1":
			writeJSON(w, 200, reportedPipeline())
		case strings.HasPrefix(r.URL.Path, "/api/v1alpha/jobs/") && serveJob(w, strings.TrimPrefix(r.URL.Path, "/api/v1alpha/jobs/")):
		default:
			writeJSON(w, 404, map[string]any{"message": "not found"})
		}
	})
	if err := criticalPathCmd.RunE(criticalPathCmd, []string{"ppl-1"}); err != nil {
		t.Fatalf("critical-path: %v", err)
	}
	var res map[string]any
	_ = json.Unmarshal(out.Bytes(), &res)
	if res["source"] != topologySourceLocal {
		t.Errorf("source = %v, want %s", res["source"], topologySourceLocal)
	}
	if res["depth"] != float64(3) {
		t.Errorf("depth = %v, want 3", res["depth"])
	}
}

func TestCriticalPathCmd_JobTimingsUnavailable_FallsBackToBlockCount(t *testing.T) {
	emptyCwd(t)
	_, out, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1alpha/pipelines/ppl-1":
			writeJSON(w, 200, reportedPipeline())
		case "/api/v1alpha/pipelines/ppl-1/describe_topology":
			writeJSON(w, 200, reportedTopology())
		default: // every job lookup 404s
			writeJSON(w, 404, map[string]any{"message": "not found"})
		}
	})
	if err := criticalPathCmd.RunE(criticalPathCmd, []string{"ppl-1"}); err != nil {
		t.Fatalf("critical-path: %v", err)
	}
	var res map[string]any
	_ = json.Unmarshal(out.Bytes(), &res)
	if res["weighted_by"] != "block_count" || res["warning"] == nil {
		t.Errorf("weighted_by/warning = %v/%v, want block_count + a warning", res["weighted_by"], res["warning"])
	}
	if res["depth"] != float64(3) {
		t.Errorf("depth = %v, want 3", res["depth"])
	}
}

func TestPipelineTopology_WarnsOnlyWithoutDependencySource(t *testing.T) {
	for _, tc := range []struct {
		name        string
		topology    bool
		wantSource  string
		wantWarning bool
	}{
		{"describe_topology available", true, topologySourceDescribe, false},
		{"no source", false, topologySourceNone, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emptyCwd(t)
			apiMock(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1alpha/pipelines/ppl-1":
					writeJSON(w, 200, reportedPipeline())
				case r.URL.Path == "/api/v1alpha/pipelines/ppl-1/describe_topology" && tc.topology:
					writeJSON(w, 200, reportedTopology())
				default:
					writeJSON(w, 404, map[string]any{"message": "not found"})
				}
			})
			topo, err := fetchTopology("ppl-1")
			if err != nil {
				t.Fatal(err)
			}
			if topo["source"] != tc.wantSource {
				t.Errorf("source = %v, want %s", topo["source"], tc.wantSource)
			}
			if _, has := topo["warning"]; has != tc.wantWarning {
				t.Errorf("warning present = %v, want %v", has, tc.wantWarning)
			}
			blocks := topoBlocksFromMap(topo)
			for _, b := range blocks {
				if b.Name == "Deploy" && tc.topology && !reflect.DeepEqual(b.Dependencies, []string{"Test"}) {
					t.Errorf("Deploy deps = %v, want [Test]", b.Dependencies)
				}
			}
		})
	}
}

func TestBlastRadius_UsesDescribeTopologyEdges(t *testing.T) {
	emptyCwd(t)
	ppl := reportedPipeline()
	blocks := ppl["blocks"].([]map[string]any)
	blocks[1]["result"] = "failed"   // Build
	blocks[3]["result"] = "canceled" // Test
	blocks[4]["result"] = "canceled" // Deploy
	_, out, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1alpha/pipelines/ppl-1":
			writeJSON(w, 200, ppl)
		case "/api/v1alpha/pipelines/ppl-1/describe_topology":
			writeJSON(w, 200, reportedTopology())
		default:
			writeJSON(w, 404, map[string]any{"message": "not found"})
		}
	})
	blastRadiusBlockFlag = ""
	if err := blastRadiusCmd.RunE(blastRadiusCmd, []string{"ppl-1"}); err != nil {
		t.Fatal(err)
	}
	var res struct {
		RootFailures []string `json:"root_failures"`
		Cascading    []string `json:"cascading"`
	}
	_ = json.Unmarshal(out.Bytes(), &res)
	if !reflect.DeepEqual(res.RootFailures, []string{"Build"}) || !reflect.DeepEqual(res.Cascading, []string{"Test", "Deploy"}) {
		t.Errorf("root=%v cascading=%v, want [Build] / [Test Deploy]", res.RootFailures, res.Cascading)
	}
}

// ---- fetchBlockDurations edge cases ----

func TestFetchBlockDurations_RunningAndNeverStartedJobs(t *testing.T) {
	apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1alpha/jobs/running":
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"create_time": "1000", "start_time": "1010"}})
		case "/api/v1alpha/jobs/queued":
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"create_time": "1000"}})
		default:
			writeJSON(w, 404, nil)
		}
	})
	got := fetchBlockDurations(client.New(), []blockTopology{
		{Name: "Running", jobIDs: []string{"running"}},
		{Name: "Queued", jobIDs: []string{"queued"}},
		{Name: "NoJobs"},
	}, time.Unix(1300, 0))
	want := map[string]int64{"Running": 300, "Queued": 0, "NoJobs": 0}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("durations = %v, want %v", got, want)
	}
}

// ---- blast-radius dependency source ----

func failedBuildPipeline() map[string]any {
	ppl := reportedPipeline()
	blocks := ppl["blocks"].([]map[string]any)
	blocks[1]["result"] = "failed"   // Build
	blocks[3]["result"] = "canceled" // Test
	blocks[4]["result"] = "canceled" // Deploy
	return ppl
}

func TestBlastRadius_ReportsSourceInBothOutputs(t *testing.T) {
	for _, block := range []string{"", "Build"} {
		emptyCwd(t)
		_, out, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1alpha/pipelines/ppl-1":
				writeJSON(w, 200, failedBuildPipeline())
			case "/api/v1alpha/pipelines/ppl-1/describe_topology":
				writeJSON(w, 200, reportedTopology())
			default:
				writeJSON(w, 404, map[string]any{"message": "not found"})
			}
		})
		blastRadiusBlockFlag = block
		if err := blastRadiusCmd.RunE(blastRadiusCmd, []string{"ppl-1"}); err != nil {
			t.Fatal(err)
		}
		blastRadiusBlockFlag = ""
		var res struct {
			Source        string   `json:"source"`
			Warning       string   `json:"warning"`
			Affected      []string `json:"affected_blocks"`
			AffectedCount int      `json:"affected_count"`
		}
		_ = json.Unmarshal(out.Bytes(), &res)
		if res.Source != topologySourceDescribe || res.Warning != "" {
			t.Errorf("block=%q source/warning = %q/%q", block, res.Source, res.Warning)
		}
		if block == "Build" && !reflect.DeepEqual(res.Affected, []string{"Test", "Deploy"}) {
			t.Errorf("affected = %v, want [Test Deploy]", res.Affected)
		}
	}
}

func TestBlastRadius_NoDependencySource_Fails(t *testing.T) {
	for _, block := range []string{"", "Build"} {
		emptyCwd(t)
		_, out, errb := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1alpha/pipelines/ppl-1":
				writeJSON(w, 200, failedBuildPipeline())
			default:
				writeJSON(w, 404, map[string]any{"message": "not found"})
			}
		})
		blastRadiusBlockFlag = block
		err := blastRadiusCmd.RunE(blastRadiusCmd, []string{"ppl-1"})
		blastRadiusBlockFlag = ""
		if err == nil {
			t.Fatalf("block=%q: expected an error without a dependency source", block)
		}
		if out.Len() != 0 {
			t.Errorf("stdout should be empty, got %s", out)
		}
		if !strings.Contains(errb.String(), "no_dependency_source") {
			t.Errorf("stderr = %s, want no_dependency_source", errb)
		}
	}
}

func TestBlastRadius_LocalYAMLFallback_SaysWorkingTree(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".semaphore"), 0o755); err != nil {
		t.Fatal(err)
	}
	yml := "version: v1.0\nblocks:\n  - name: Lint\n    dependencies: []\n  - name: Build\n    dependencies: []\n  - name: Docs\n    dependencies: []\n  - name: Test\n    dependencies: [Build]\n  - name: Deploy\n    dependencies: [Test]\n"
	if err := os.WriteFile(filepath.Join(dir, ".semaphore", "semaphore.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	_, out, _ := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1alpha/pipelines/ppl-1":
			writeJSON(w, 200, failedBuildPipeline())
		case "/api/v1alpha/pipelines/ppl-1/describe_topology":
			writeJSON(w, 403, map[string]any{"message": "forbidden"})
		default:
			writeJSON(w, 404, map[string]any{"message": "not found"})
		}
	})
	blastRadiusBlockFlag = ""
	if err := blastRadiusCmd.RunE(blastRadiusCmd, []string{"ppl-1"}); err != nil {
		t.Fatal(err)
	}
	var res struct {
		Source    string   `json:"source"`
		Warning   string   `json:"warning"`
		Cascading []string `json:"cascading"`
	}
	_ = json.Unmarshal(out.Bytes(), &res)
	if res.Source != topologySourceLocal || !reflect.DeepEqual(res.Cascading, []string{"Test", "Deploy"}) {
		t.Errorf("source/cascading = %q/%v", res.Source, res.Cascading)
	}
	for _, want := range []string{"working tree", "HTTP 403"} {
		if !strings.Contains(res.Warning, want) {
			t.Errorf("warning %q should contain %q", res.Warning, want)
		}
	}
}

func TestDescribeTopologyFailureReasonSurfaces(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"forbidden", 403, "HTTP 403"},
		{"server error", 503, "HTTP 503"},
		{"empty list", 200, "returned no blocks"},
	} {
		for _, cmdName := range []string{"critical-path", "blast-radius", "topology"} {
			t.Run(tc.name+"/"+cmdName, func(t *testing.T) {
				emptyCwd(t)
				_, out, errb := apiMock(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1alpha/pipelines/ppl-1":
						writeJSON(w, 200, failedBuildPipeline())
					case "/api/v1alpha/pipelines/ppl-1/describe_topology":
						if tc.status == 200 {
							writeJSON(w, 200, []map[string]any{})
						} else {
							writeJSON(w, tc.status, map[string]any{"message": "x"})
						}
					default:
						writeJSON(w, 404, map[string]any{"message": "not found"})
					}
				})
				blastRadiusBlockFlag = ""
				var err error
				switch cmdName {
				case "critical-path":
					err = criticalPathCmd.RunE(criticalPathCmd, []string{"ppl-1"})
				case "blast-radius":
					err = blastRadiusCmd.RunE(blastRadiusCmd, []string{"ppl-1"})
				default:
					err = pipelineTopologyCmd.RunE(pipelineTopologyCmd, []string{"ppl-1"})
				}
				text := errb.String()
				if cmdName == "topology" {
					// topology still lists blocks and carries the reason in its warning.
					if err != nil {
						t.Fatal(err)
					}
					text = out.String()
				} else if err == nil {
					t.Fatal("expected a failure")
				}
				if !strings.Contains(text, tc.want) {
					t.Errorf("output %s should contain %q", text, tc.want)
				}
			})
		}
	}
}

func TestDescribeTopology_IgnoresBlocksEnvelope(t *testing.T) {
	emptyCwd(t)
	apiMock(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1alpha/pipelines/ppl-1":
			writeJSON(w, 200, reportedPipeline())
		case "/api/v1alpha/pipelines/ppl-1/describe_topology":
			writeJSON(w, 200, map[string]any{"blocks": reportedTopology()})
		default:
			writeJSON(w, 404, map[string]any{"message": "not found"})
		}
	})
	topo, err := fetchTopology("ppl-1")
	if err != nil {
		t.Fatal(err)
	}
	if topo["source"] != topologySourceNone {
		t.Errorf("source = %v, want %s (envelope is not a supported shape)", topo["source"], topologySourceNone)
	}
}
