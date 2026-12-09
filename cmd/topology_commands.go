package cmd

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/client"
	"github.com/semaphoreio/sem-ai/pkg/config"
	"github.com/semaphoreio/sem-ai/pkg/output"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// --- pipeline topology subcommand ---

var pipelineTopologyCmd = &cobra.Command{
	Use:   "topology <pipeline-id>",
	Short: "Show block dependency graph for a pipeline",
	Args:  cobra.ExactArgs(1),
	Example: `  sem-ai pipeline topology <pipeline-id>
  sem-ai pipeline topology <pipeline-id> --format table`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !config.IsConfigured() {
			return fmt.Errorf("not configured; run 'sem-ai connect' first")
		}
		topo, err := fetchTopology(args[0])
		if err != nil {
			output.Error("api_error", err.Error(), 1)
			return err
		}
		output.Result(topo)
		return nil
	},
}

// --- critical-path standalone command ---

var criticalPathCmd = &cobra.Command{
	Use:   "critical-path <pipeline-id>",
	Short: "Show the longest dependency chain (bottleneck) in a pipeline",
	Long: `Shows the chain of dependent blocks that took the longest, which is the
part of the pipeline that sets its wall-clock time.

Block dependencies come from the pipeline's stored definition
(describe_topology). Each block is weighted by its wall time: from its first
job's creation to its last job's finish, so queue time counts. If job timings
cannot be read, the longest chain by block count is shown instead and
"weighted_by" says so. If no dependency information is available at all the
command fails instead of guessing.`,
	Args:    cobra.ExactArgs(1),
	Example: `  sem-ai critical-path <pipeline-id>`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !config.IsConfigured() {
			return fmt.Errorf("not configured; run 'sem-ai connect' first")
		}
		c := client.New()
		td, err := loadTopology(c, args[0])
		if err != nil {
			output.Error("api_error", err.Error(), 1)
			return err
		}

		if len(td.blocks) == 0 {
			output.Result(map[string]any{
				"pipeline_id":   args[0],
				"critical_path": []string{},
				"message":       "no blocks found",
			})
			return nil
		}

		if td.source == topologySourceNone {
			err := fmt.Errorf("%s", td.noSourceError())
			output.Error("no_dependency_source", err.Error(), 1)
			return err
		}

		durations := fetchBlockDurations(c, td.blocks, time.Now())
		path := computeCriticalPath(td.blocks, durations)

		result := map[string]any{
			"pipeline_id":   args[0],
			"critical_path": path,
			"depth":         len(path),
			"total_blocks":  len(td.blocks),
			"source":        td.source,
		}
		if durations != nil {
			var total int64
			perBlock := make([]map[string]any, 0, len(path))
			for _, name := range path {
				total += durations[name]
				perBlock = append(perBlock, map[string]any{"block": name, "duration_seconds": durations[name]})
			}
			result["weighted_by"] = "duration"
			result["duration_seconds"] = total
			result["blocks"] = perBlock
		} else {
			result["weighted_by"] = "block_count"
			result["warning"] = "job timings unavailable; longest chain is by block count, not time"
		}
		if td.warning != "" {
			if w, ok := result["warning"].(string); ok {
				result["warning"] = w + "; " + td.warning
			} else {
				result["warning"] = td.warning
			}
		}
		output.Result(result)
		return nil
	},
}

// --- blast-radius standalone command ---

var blastRadiusBlockFlag string

var blastRadiusCmd = &cobra.Command{
	Use:   "blast-radius <pipeline-id>",
	Short: "Show which blocks were affected by failures in a pipeline",
	Args:  cobra.ExactArgs(1),
	Example: `  sem-ai blast-radius <pipeline-id>
  sem-ai blast-radius <pipeline-id> --block "Build project"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !config.IsConfigured() {
			return fmt.Errorf("not configured; run 'sem-ai connect' first")
		}

		td, err := loadTopology(client.New(), args[0])
		if err != nil {
			output.Error("api_error", err.Error(), 1)
			return err
		}
		if len(td.blocks) > 0 && td.source == topologySourceNone {
			err := fmt.Errorf("%s", td.noSourceError())
			output.Error("no_dependency_source", err.Error(), 1)
			return err
		}

		blocksTyped := td.blocks
		blockMap := map[string]*blockTopology{}
		for i := range blocksTyped {
			blockMap[blocksTyped[i].Name] = &blocksTyped[i]
		}

		rootFailures, cascading := computeBlastRadius(blocksTyped)

		// If --block specified, show blast radius for that specific block
		if blastRadiusBlockFlag != "" {
			var affected []string
			visited := map[string]bool{}
			queue := []string{blastRadiusBlockFlag}
			for len(queue) > 0 {
				current := queue[0]
				queue = queue[1:]
				for _, bt := range blocksTyped {
					if visited[bt.Name] {
						continue
					}
					for _, dep := range bt.Dependencies {
						if dep == current {
							affected = append(affected, bt.Name)
							visited[bt.Name] = true
							queue = append(queue, bt.Name)
							break
						}
					}
				}
			}

			res := map[string]any{
				"pipeline_id":     args[0],
				"source_block":    blastRadiusBlockFlag,
				"affected_blocks": affected,
				"affected_count":  len(affected),
				"source":          td.source,
			}
			if td.warning != "" {
				res["warning"] = td.warning
			}
			output.Result(res)
			return nil
		}

		if rootFailures == nil {
			rootFailures = []string{}
		}
		if cascading == nil {
			cascading = []string{}
		}

		res := map[string]any{
			"pipeline_id":     args[0],
			"root_failures":   rootFailures,
			"cascading":       cascading,
			"total_blocks":    len(blockMap),
			"total_failed":    len(rootFailures),
			"total_cascading": len(cascading),
			"source":          td.source,
		}
		if td.warning != "" {
			res["warning"] = td.warning
		}
		output.Result(res)
		return nil
	},
}

// blockTopology holds block info with dependencies and runtime state.
type blockTopology struct {
	Name         string   `json:"name"`
	State        string   `json:"state"`
	Result       string   `json:"result"`
	Dependencies []string `json:"dependencies"`
	// jobIDs are the block's job ids from the detailed pipeline, used to
	// weight the critical path by time. Not part of the output.
	jobIDs []string
}

// computeCriticalPath returns the heaviest dependency chain through the block
// DAG. With durations (block name -> seconds) a chain's weight is the sum of
// its blocks' durations; ties, and the nil-durations case, go to the chain
// with more blocks. Remaining ties keep the first chain in block order.
// Dependencies on unknown blocks are ignored, and a dependency cycle (which
// Semaphore rejects, but a local YAML could hold) is cut instead of recursing
// forever.
func computeCriticalPath(blocks []blockTopology, durations map[string]int64) []string {
	blockMap := map[string]*blockTopology{}
	for i := range blocks {
		blockMap[blocks[i].Name] = &blocks[i]
	}

	type chain struct {
		path     []string
		duration int64
	}
	heavier := func(a, b chain) bool {
		if a.duration != b.duration {
			return a.duration > b.duration
		}
		return len(a.path) > len(b.path)
	}

	memo := map[string]chain{}
	visiting := map[string]bool{}
	var longest func(name string) chain
	longest = func(name string) chain {
		if cached, ok := memo[name]; ok {
			return cached
		}
		visiting[name] = true
		var best chain
		for _, dep := range blockMap[name].Dependencies {
			if blockMap[dep] == nil || visiting[dep] {
				continue
			}
			if p := longest(dep); heavier(p, best) {
				best = p
			}
		}
		visiting[name] = false
		path := make([]string, len(best.path)+1)
		copy(path, best.path)
		path[len(best.path)] = name
		memo[name] = chain{path: path, duration: best.duration + durations[name]}
		return memo[name]
	}

	var crit chain
	for _, b := range blocks {
		if p := longest(b.Name); heavier(p, crit) {
			crit = p
		}
	}
	if crit.path == nil {
		return []string{}
	}
	return crit.path
}

// unixField decodes a timestamp the jobs API may render as a JSON number or
// as a string of unix seconds (int64 fields over the gateway).
type unixField int64

func (u *unixField) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		if s == "" {
			*u = 0
			return nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*u = unixField(n)
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*u = unixField(n)
	return nil
}

// maxJobTimingFetches bounds concurrent GET /jobs/<id> calls.
const maxJobTimingFetches = 8

// fetchBlockDurations returns each block's wall time in seconds: from its
// first job's create time to its last job's finish time (now, for a job still
// running). A block whose jobs never started counts as 0. Returns nil if any
// job's timing could not be read, so the caller falls back to block count
// instead of ranking on partial data.
func fetchBlockDurations(c *client.Client, blocks []blockTopology, now time.Time) map[string]int64 {
	type timing struct{ create, start, finish int64 }
	type job struct {
		block, id string
	}
	var jobs []job
	for _, b := range blocks {
		for _, id := range b.jobIDs {
			jobs = append(jobs, job{b.Name, id})
		}
	}

	timings := make([]timing, len(jobs))
	failed := make([]bool, len(jobs))
	sem := make(chan struct{}, maxJobTimingFetches)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			resp, err := c.Get("jobs", id)
			if err != nil || resp.StatusCode != 200 {
				failed[i] = true
				return
			}
			var body struct {
				Metadata struct {
					CreateTime unixField `json:"create_time"`
					StartTime  unixField `json:"start_time"`
					FinishTime unixField `json:"finish_time"`
				} `json:"metadata"`
			}
			if json.Unmarshal(resp.Body, &body) != nil {
				failed[i] = true
				return
			}
			timings[i] = timing{int64(body.Metadata.CreateTime), int64(body.Metadata.StartTime), int64(body.Metadata.FinishTime)}
		}(i, j.id)
	}
	wg.Wait()

	type span struct{ first, last int64 }
	spans := map[string]*span{}
	for i, j := range jobs {
		if failed[i] {
			return nil
		}
		t := timings[i]
		begin := t.create
		if begin == 0 {
			begin = t.start
		}
		if begin == 0 || (t.start == 0 && t.finish == 0) {
			continue // never started
		}
		end := t.finish
		if end == 0 {
			end = now.Unix()
		}
		sp := spans[j.block]
		if sp == nil {
			spans[j.block] = &span{begin, end}
			continue
		}
		if begin < sp.first {
			sp.first = begin
		}
		if end > sp.last {
			sp.last = end
		}
	}

	durations := make(map[string]int64, len(blocks))
	for _, b := range blocks {
		if sp := spans[b.Name]; sp != nil && sp.last > sp.first {
			durations[b.Name] = sp.last - sp.first
		} else {
			durations[b.Name] = 0
		}
	}
	return durations
}

// computeBlastRadius identifies root failures and cascading blocks.
func computeBlastRadius(blocks []blockTopology) (rootFailures, cascading []string) {
	blockMap := map[string]*blockTopology{}
	for i := range blocks {
		blockMap[blocks[i].Name] = &blocks[i]
	}

	for _, bt := range blocks {
		if bt.Result != "failed" {
			continue
		}
		allDepsPassed := true
		for _, dep := range bt.Dependencies {
			if depBt, ok := blockMap[dep]; ok {
				if depBt.Result != "passed" {
					allDepsPassed = false
					break
				}
			}
		}
		if allDepsPassed {
			rootFailures = append(rootFailures, bt.Name)
		}
	}

	for _, bt := range blocks {
		if bt.Result == "stopped" || bt.Result == "canceled" || bt.Result == "" {
			for _, dep := range bt.Dependencies {
				if depBt, ok := blockMap[dep]; ok {
					if depBt.Result == "failed" || depBt.Result == "stopped" || depBt.Result == "canceled" {
						cascading = append(cascading, bt.Name)
						break
					}
				}
			}
		}
	}

	return rootFailures, cascading
}

const (
	topologySourceDescribe = "v1alpha+describe_topology"
	topologySourceLocal    = "v1alpha+local"
	topologySourceNone     = "v1alpha+none"

	// blocksWithoutEdgesNote is appended where blocks are still listed.
	blocksWithoutEdgesNote = "blocks are shown without dependency edges"
)

// topologyData is the assembled topology before rendering.
type topologyData struct {
	blocks []blockTopology
	source string
	// describeReason is why describe_topology gave no dependencies (HTTP
	// status, request error, or an empty answer). Empty when it was used.
	describeReason string
	// warning is set when the dependencies come from the local working tree.
	warning string
}

// noSourceError is the message when no dependency source exists. It keeps
// why describe_topology failed so a 403 or a 5xx is not reported as "no data".
func (td *topologyData) noSourceError() string {
	reason := td.describeReason
	if reason == "" {
		reason = "no data"
	}
	return "block dependencies unavailable: describe_topology failed (" + reason + ") and no local pipeline YAML matched"
}

// fetchTopology renders the topology for 'pipeline topology' and
// 'pipeline topology'. When no dependency source was found it says so in
// "warning" instead of passing edge-less blocks off as the real graph.
func fetchTopology(pipelineID string) (map[string]interface{}, error) {
	td, err := loadTopology(client.New(), pipelineID)
	if err != nil {
		return nil, err
	}
	result := map[string]interface{}{
		"pipeline_id": pipelineID,
		"blocks":      td.blocks,
		"total":       len(td.blocks),
		"source":      td.source,
	}
	if td.source == topologySourceNone && len(td.blocks) > 0 {
		result["warning"] = td.noSourceError() + "; " + blocksWithoutEdgesNote
	} else if td.warning != "" {
		result["warning"] = td.warning
	}
	return result, nil
}

// loadTopology combines the detailed pipeline (block state, result, job ids)
// with the block dependencies. Dependencies come from describe_topology, which
// serves the pipeline's stored definition with implicit dependencies already
// made explicit. The local .semaphore YAML is only a fallback for when that
// call fails, since it reads the working tree and not the pipeline's commit.
func loadTopology(c *client.Client, pipelineID string) (*topologyData, error) {
	params := url.Values{}
	params.Set("detailed", "true")
	pplResp, err := c.ListWithParams("pipelines/"+pipelineID, params)
	if err != nil {
		return nil, err
	}
	if pplResp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d: %s", pplResp.StatusCode, string(pplResp.Body))
	}

	var pplData struct {
		Pipeline struct {
			YAMLFile   string `json:"yaml_file_name"`
			WorkingDir string `json:"working_directory"`
		} `json:"pipeline"`
		Blocks []struct {
			Name   string `json:"name"`
			State  string `json:"state"`
			Result string `json:"result"`
			Jobs   []struct {
				JobID string `json:"job_id"`
			} `json:"jobs"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(pplResp.Body, &pplData); err != nil {
		return nil, fmt.Errorf("failed to parse pipeline: %w", err)
	}

	source := topologySourceNone
	var warning string
	deps, reason := describeTopologyDeps(c, pipelineID)
	if deps != nil {
		source = topologySourceDescribe
	} else {
		yamlFile := pplData.Pipeline.YAMLFile
		if yamlFile == "" {
			yamlFile = "semaphore.yml"
		}
		workingDir := pplData.Pipeline.WorkingDir
		if workingDir == "" {
			workingDir = ".semaphore"
		}
		if local := localPipelineDeps(workingDir, yamlFile); local != nil {
			deps = local
			source = topologySourceLocal
			warning = fmt.Sprintf("describe_topology failed (%s); dependencies read from the local working tree (%s), which may be a different commit than the pipeline's", reason, filepath.Join(workingDir, yamlFile))
		}
	}

	blocks := make([]blockTopology, 0, len(pplData.Blocks))
	for _, b := range pplData.Blocks {
		bt := blockTopology{
			Name:         b.Name,
			State:        b.State,
			Result:       b.Result,
			Dependencies: deps[b.Name],
		}
		if bt.Dependencies == nil {
			bt.Dependencies = []string{}
		}
		for _, j := range b.Jobs {
			if j.JobID != "" {
				bt.jobIDs = append(bt.jobIDs, j.JobID)
			}
		}
		blocks = append(blocks, bt)
	}
	return &topologyData{blocks: blocks, source: source, describeReason: reason, warning: warning}, nil
}

// describeTopologyDeps reads block dependencies from
// GET pipelines/<id>/describe_topology, which returns a bare array of
// {name, jobs, dependencies} per block. When it returns nil deps, reason says
// why: a request error, the HTTP status (403, 5xx, ...), an unreadable body,
// or an empty block list (for example a definition that is not stored yet).
func describeTopologyDeps(c *client.Client, pipelineID string) (deps map[string][]string, reason string) {
	resp, err := c.Get("pipelines", pipelineID+"/describe_topology")
	if err != nil {
		return nil, "request error: " + err.Error()
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	var blocks []struct {
		Name         string   `json:"name"`
		Dependencies []string `json:"dependencies"`
	}
	if err := json.Unmarshal(resp.Body, &blocks); err != nil {
		return nil, "unreadable response"
	}
	if len(blocks) == 0 {
		return nil, "returned no blocks"
	}
	deps = make(map[string][]string, len(blocks))
	for _, b := range blocks {
		if b.Dependencies == nil {
			b.Dependencies = []string{}
		}
		deps[b.Name] = b.Dependencies
	}
	return deps, ""
}

// parseYAMLDependencies extracts block dependency info from a Semaphore pipeline YAML.
func parseYAMLDependencies(yamlContent []byte) map[string][]string {
	var pipeline struct {
		Blocks []struct {
			Name         string   `yaml:"name"`
			Dependencies []string `yaml:"dependencies"`
		} `yaml:"blocks"`
	}

	if err := yaml.Unmarshal(yamlContent, &pipeline); err != nil {
		return nil
	}

	if len(pipeline.Blocks) == 0 {
		return nil
	}

	// Semaphore's rule: when no block declares dependencies, blocks run in
	// order, each depending on the one before it. Otherwise a missing
	// dependencies field means none.
	implicit := true
	for _, b := range pipeline.Blocks {
		if b.Dependencies != nil {
			implicit = false
			break
		}
	}

	deps := map[string][]string{}
	for i, b := range pipeline.Blocks {
		switch {
		case b.Dependencies != nil:
			deps[b.Name] = b.Dependencies
		case implicit && i > 0:
			deps[b.Name] = []string{pipeline.Blocks[i-1].Name}
		default:
			deps[b.Name] = []string{}
		}
	}
	return deps
}

// localPipelineDeps reads the pipeline YAML from the local working tree
// (e.g. .semaphore/semaphore.yml) and extracts block dependencies. Returns
// nil if the file is missing or has no parseable blocks.
func localPipelineDeps(workingDir, yamlFile string) map[string][]string {
	data, err := os.ReadFile(filepath.Join(workingDir, yamlFile))
	if err != nil {
		return nil
	}
	return parseYAMLDependencies(data)
}

// topoBlocksFromMap extracts []blockTopology from the topology result map.
func topoBlocksFromMap(topo map[string]interface{}) []blockTopology {
	// Try direct typed assertion first
	if typed, ok := topo["blocks"].([]blockTopology); ok {
		return typed
	}

	// Re-marshal and unmarshal
	raw, err := json.Marshal(topo["blocks"])
	if err != nil {
		return nil
	}
	var blocks []blockTopology
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	return blocks
}

func init() {
	blastRadiusCmd.Flags().StringVar(&blastRadiusBlockFlag, "block", "", "show blast radius for a specific block")

	pipelineCmd.AddCommand(pipelineTopologyCmd)
	rootCmd.AddCommand(criticalPathCmd)
	rootCmd.AddCommand(blastRadiusCmd)
}
