package testrun

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Pipeline is the part of a pipeline YAML that selection needs: block and
// job names, and dependencies.
type Pipeline struct {
	Blocks []PipelineBlock
	// HasDependencies is true when any block declares dependencies. Without
	// them, blocks run in sequence and every earlier block is an ancestor.
	HasDependencies bool
}

// PipelineBlock is one block of a pipeline.
type PipelineBlock struct {
	Name         string
	Dependencies []string
	Jobs         []PipelineJob
}

// PipelineJob is one job of a block.
type PipelineJob struct {
	Name      string
	HasMatrix bool
}

// ParsePipeline reads block and job names from a pipeline YAML.
func ParsePipeline(data []byte) (*Pipeline, error) {
	var raw struct {
		Blocks []struct {
			Name         string    `yaml:"name"`
			Dependencies *[]string `yaml:"dependencies"`
			Task         struct {
				Jobs []struct {
					Name   string `yaml:"name"`
					Matrix any    `yaml:"matrix"`
				} `yaml:"jobs"`
			} `yaml:"task"`
		} `yaml:"blocks"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	p := &Pipeline{}
	for _, b := range raw.Blocks {
		pb := PipelineBlock{Name: b.Name}
		if b.Dependencies != nil {
			p.HasDependencies = true
			pb.Dependencies = *b.Dependencies
		}
		for _, j := range b.Task.Jobs {
			pb.Jobs = append(pb.Jobs, PipelineJob{Name: j.Name, HasMatrix: j.Matrix != nil})
		}
		p.Blocks = append(p.Blocks, pb)
	}
	return p, nil
}

// Block returns the block with the given name, or nil.
func (p *Pipeline) Block(name string) *PipelineBlock {
	for i := range p.Blocks {
		if p.Blocks[i].Name == name {
			return &p.Blocks[i]
		}
	}
	return nil
}

// Job returns the job with the given name in the block, or nil.
func (b *PipelineBlock) Job(name string) *PipelineJob {
	for i := range b.Jobs {
		if b.Jobs[i].Name == name {
			return &b.Jobs[i]
		}
	}
	return nil
}

// JobNames lists the block's job names.
func (b *PipelineBlock) JobNames() []string {
	out := make([]string, len(b.Jobs))
	for i, j := range b.Jobs {
		out[i] = j.Name
	}
	return out
}

// BlockNames lists every block name in pipeline order.
func (p *Pipeline) BlockNames() []string {
	out := make([]string, len(p.Blocks))
	for i, b := range p.Blocks {
		out[i] = b.Name
	}
	return out
}

// Ancestors returns the blocks a block waits for, transitively, in pipeline
// order. Without dependencies anywhere, every earlier block is an ancestor.
func (p *Pipeline) Ancestors(name string) []string {
	if !p.HasDependencies {
		var out []string
		for _, b := range p.Blocks {
			if b.Name == name {
				return out
			}
			out = append(out, b.Name)
		}
		return out
	}
	seen := map[string]bool{}
	var visit func(string)
	visit = func(n string) {
		b := p.Block(n)
		if b == nil {
			return
		}
		for _, d := range b.Dependencies {
			if !seen[d] {
				seen[d] = true
				visit(d)
			}
		}
	}
	visit(name)
	var out []string
	for _, b := range p.Blocks {
		if seen[b.Name] {
			out = append(out, b.Name)
		}
	}
	return out
}

// MatchInclude returns the "block/job" names an include rule keeps, using
// the same glob rules as the transform. An empty result means the transform
// would reject the rule.
func (p *Pipeline) MatchInclude(r IncludeRule) []string {
	var out []string
	for _, b := range p.Blocks {
		if !MatchName(r.Block, b.Name) {
			continue
		}
		if r.Job == "" {
			out = append(out, b.Name)
			continue
		}
		for _, j := range b.Jobs {
			if MatchName(r.Job, j.Name) {
				out = append(out, b.Name+" / "+j.Name)
			}
		}
	}
	return out
}

// CheckTarget reports a TARGET_NOT_IN_PIPELINE problem for a target whose
// block, job or with_jobs entries are missing from the pipeline, or "" when
// everything is there.
func (p *Pipeline) CheckTarget(t *Target) string {
	b := p.Block(t.Block)
	if b == nil {
		return fmt.Sprintf("target %q: block %q is not in the pipeline%s", t.ID, t.Block, didYouMean(t.Block, p.BlockNames()))
	}
	var missing []string
	j := b.Job(t.Job)
	if j == nil {
		missing = append(missing, fmt.Sprintf("job %q is not in block %q%s", t.Job, t.Block, didYouMean(t.Job, b.JobNames())))
	} else if j.HasMatrix && t.Parallelism != nil {
		missing = append(missing, fmt.Sprintf("job %q uses matrix, so parallelism can't be set on it", t.Job))
	}
	for _, w := range t.WithJobs {
		if b.Job(w) == nil {
			missing = append(missing, fmt.Sprintf("with_jobs entry %q is not in block %q%s", w, t.Block, didYouMean(w, b.JobNames())))
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("target %q: %s", t.ID, strings.Join(missing, "; "))
}

func didYouMean(name string, candidates []string) string {
	c := closest(name, candidates, 3)
	if len(c) == 0 {
		return ""
	}
	return fmt.Sprintf(" (closest: %s)", quoteAll(c))
}

func quoteAll(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(q, ", ")
}

// closest returns up to n candidates nearest to name, best first. Candidates
// that share nothing with name are left out.
func closest(name string, candidates []string, n int) []string {
	type scored struct {
		s string
		d int
	}
	lname := strings.ToLower(name)
	var list []scored
	for _, c := range candidates {
		lc := strings.ToLower(c)
		d := levenshtein(lname, lc)
		if strings.Contains(lc, lname) || strings.Contains(lname, lc) {
			d = d / 2
		}
		limit := max(len(lname), len(lc))/2 + 1
		if d > limit {
			continue
		}
		list = append(list, scored{c, d})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].d < list[j].d })
	var out []string
	for i := 0; i < len(list) && i < n; i++ {
		out = append(out, list[i].s)
	}
	return out
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}
