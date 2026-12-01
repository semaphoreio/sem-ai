package testrun

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
)

// SelectionParam is the workflow parameter that carries the selection.
const SelectionParam = "SEM_SELECTION"

// MaxSelectionBytes is the Phase 1 budget for SEM_SELECTION (contract §3.4,
// Appendix A).
const MaxSelectionBytes = 32 * 1024

// SelectionV1 is the SEM_SELECTION v1 wire format (contract Appendix A).
type SelectionV1 struct {
	V            int               `json:"v"`
	PipelineFile string            `json:"pipeline_file,omitempty"`
	Label        string            `json:"label,omitempty"`
	Targets      []SelectionTarget `json:"targets"`
	Include      []IncludeRule     `json:"include,omitempty"`
}

// SelectionTarget is one target of a SEM_SELECTION v1 selection.
type SelectionTarget struct {
	Block       string   `json:"block"`
	Job         string   `json:"job"`
	Mode        string   `json:"mode"`
	Tests       []string `json:"tests,omitempty"`
	Env         string   `json:"env,omitempty"`
	Format      string   `json:"format,omitempty"`
	Parallelism *int     `json:"parallelism,omitempty"`
	WithJobs    []string `json:"with_jobs,omitempty"`
}

// EncodeSelection returns the compact JSON sent as SEM_SELECTION. HTML
// characters are not escaped, so the size is what the transform reads.
func EncodeSelection(s SelectionV1) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Plan is what a run will execute, ready to send.
type Plan struct {
	Targets   []PlanTarget
	Selection SelectionV1
	Encoded   []byte
	Warnings  []string
}

// ExpandProfiles turns profile names into include rules. Unknown names are
// ignored with a warning that lists the closest profile, since a misspelled
// profile shouldn't stop the tests from running.
func ExpandProfiles(cfg *Config, names []string) ([]IncludeRule, []string) {
	var rules []IncludeRule
	var warnings []string
	seen := map[IncludeRule]bool{}
	for _, n := range names {
		p := cfg.ProfileByName(n)
		if p == nil {
			msg := fmt.Sprintf("unknown profile %q ignored", n)
			if c := closest(n, cfg.ProfileNames(), 1); len(c) > 0 {
				msg += fmt.Sprintf("; did you mean %q?", c[0])
			}
			if names := cfg.ProfileNames(); len(names) > 0 {
				msg += " Profiles: " + strings.Join(names, ", ")
			} else {
				msg += " selective.yml defines no profiles"
			}
			warnings = append(warnings, msg)
			continue
		}
		for _, r := range p.Rules {
			if !seen[r] {
				seen[r] = true
				rules = append(rules, r)
			}
		}
	}
	return rules, warnings
}

// BuildPlan builds the plan and the SEM_SELECTION v1 document from the
// resolved picks and include rules. Include rules that match nothing in the
// pipeline are dropped with a warning, because the transform rejects them.
// When the encoded selection is over budget, the targets with the longest
// test lists are coarsened to whole jobs (contract §3.4).
func BuildPlan(cfg *Config, pl *Pipeline, picks []Pick, include []IncludeRule) (*Plan, *Error) {
	plan := &Plan{}

	var kept []IncludeRule
	for _, r := range include {
		if len(pl.MatchInclude(r)) == 0 {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("include rule %q matches no job in %s at this commit; ignored", r.String(), cfg.PipelineFile))
			continue
		}
		kept = append(kept, r)
	}

	sel := SelectionV1{V: 1, Targets: []SelectionTarget{}, Include: kept}
	if base := path.Base(cfg.PipelineFile); base != "semaphore.yml" {
		sel.PipelineFile = base
	}

	for _, pk := range picks {
		t := pk.Target
		st := SelectionTarget{Block: t.Block, Job: t.Job, Mode: ModeWholeJob, Parallelism: t.Parallelism, WithJobs: t.WithJobs}
		pt := PlanTarget{Target: t.ID, Block: t.Block, Job: t.Job, Mode: ModeWholeJob, Tests: []string{}, SetupBlocks: pl.Ancestors(t.Block), Note: pk.Note}
		if pt.SetupBlocks == nil {
			pt.SetupBlocks = []string{}
		}
		if !pk.Whole && len(pk.Tests) > 0 {
			st.Mode, st.Tests, st.Env = ModeSelected, pk.Tests, t.Env
			if t.Format != FormatSpace {
				st.Format = t.Format
			}
			pt.Mode, pt.Tests, pt.Note = ModeSelected, pk.Tests, ""
		}
		sel.Targets = append(sel.Targets, st)
		plan.Targets = append(plan.Targets, pt)
	}

	for {
		enc, err := EncodeSelection(sel)
		if err != nil {
			return nil, &Error{Code: CodePlatformUnavailable, Message: "could not encode the selection: " + err.Error(), Fix: "Report this as a sem-ai bug.", Retry: RetryNo}
		}
		if len(enc) <= MaxSelectionBytes {
			plan.Selection, plan.Encoded = sel, enc
			return plan, nil
		}
		i := largestSelected(sel)
		if i < 0 {
			return nil, &Error{
				Code:    CodeSelectionTooLarge,
				Message: fmt.Sprintf("The selection is %d bytes even with every target running its whole job; the limit is %d.", len(enc), MaxSelectionBytes),
				Fix:     "Narrow the selection: pass fewer include profiles.",
				Retry:   RetryAfterFix,
			}
		}
		n := len(sel.Targets[i].Tests)
		sel.Targets[i] = SelectionTarget{Block: sel.Targets[i].Block, Job: sel.Targets[i].Job, Mode: ModeWholeJob, Parallelism: sel.Targets[i].Parallelism, WithJobs: sel.Targets[i].WithJobs}
		plan.Targets[i].Mode, plan.Targets[i].Tests = ModeWholeJob, []string{}
		plan.Targets[i].Note = "coarsened: list over budget"
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("coarsened: list over budget: target %s runs its whole job (%d selected entries didn't fit in %d KiB)", plan.Targets[i].Target, n, MaxSelectionBytes/1024))
	}
}

// largestSelected returns the index of the selected-mode target with the
// longest encoded test list, or -1.
func largestSelected(sel SelectionV1) int {
	best, bestSize := -1, -1
	for i, t := range sel.Targets {
		if t.Mode != ModeSelected {
			continue
		}
		b, _ := json.Marshal(t.Tests)
		if len(b) > bestSize {
			best, bestSize = i, len(b)
		}
	}
	return best
}

// IdempotencyKey is sha256(project, commit, normalized plan and include)
// (contract §3.5). The encoded selection is the normalized plan: targets in
// config order, tests deduplicated, include rules expanded.
func IdempotencyKey(projectID, sha string, encoded []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n", projectID, sha)
	h.Write(encoded)
	return hex.EncodeToString(h.Sum(nil))
}

// PlanFromSelection rebuilds plan targets from a SEM_SELECTION value, for
// `test status` on a run this checkout has no record of. Target ids come from
// cfg when it has a target for the block and job.
func PlanFromSelection(encoded string, cfg *Config) ([]PlanTarget, error) {
	var sel SelectionV1
	if err := json.Unmarshal([]byte(encoded), &sel); err != nil {
		return nil, err
	}
	var out []PlanTarget
	for _, t := range sel.Targets {
		id := t.Block + " / " + t.Job
		if cfg != nil {
			for _, ct := range cfg.Targets {
				if ct.Block == t.Block && ct.Job == t.Job {
					id = ct.ID
				}
			}
		}
		pt := PlanTarget{Target: id, Block: t.Block, Job: t.Job, Mode: t.Mode, Tests: t.Tests, SetupBlocks: []string{}}
		if pt.Tests == nil || pt.Mode != ModeSelected {
			pt.Tests = []string{}
		}
		out = append(out, pt)
	}
	return out, nil
}

// UncommittedUnder splits uncommitted paths into those under the given
// targets and the rest.
func UncommittedUnder(paths []string, targets []*Target) (under, other []string) {
	for _, p := range paths {
		owned := false
		for _, t := range targets {
			if t.Owns(p) {
				owned = true
				break
			}
		}
		if owned {
			under = append(under, p)
		} else {
			other = append(other, p)
		}
	}
	sort.Strings(under)
	return under, other
}
