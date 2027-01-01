//go:build perf

package perf

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// runResult is the machine-readable result of one run (results.json).
type runResult struct {
	RunID     string    `json:"runId"`
	StartedAt time.Time `json:"startedAt"`
	Scenario  string    `json:"scenario"`
	Tier      string    `json:"tier"`
	Container string    `json:"container"`
	ColdMode  string    `json:"coldMode"`
	Reps      int       `json:"reps"`
	// Build is the commit the harness ran from, when git could tell.
	Build *buildInfo `json:"build,omitempty"`
	// OtherContainers is the number of other containers running on the
	// Docker host when the measurement started.
	OtherContainers int               `json:"otherRunningContainers"`
	Layouts         []layoutInfo      `json:"layouts"`
	Dataset         *datasetInfo      `json:"dataset"`
	NewTenant       map[string]any    `json:"newTenant,omitempty"`
	Settings        map[string]string `json:"settings"`
	Results         []entryResult     `json:"results"`
	Notes           []string          `json:"notes,omitempty"`
	FinishedAt      time.Time         `json:"finishedAt"`
}

type layoutInfo struct {
	Name     string  `json:"name"`
	Overlay  string  `json:"overlay,omitempty"`
	Down     string  `json:"down,omitempty"`
	ApplySec float64 `json:"applySeconds,omitempty"`
}

// createRunDir creates the run's directory when the run starts, so a run
// whose id is taken fails before any work. The run id is predictable, so
// nothing already at dir is used: the directory is created (0700) and
// refused if anything is there, a link included.
func createRunDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("create the run directory: %w", err)
	}
	return nil
}

// writeResults writes results.json, report.md and summary.md into dir, the
// run's directory; each file is created exclusively (0600).
func writeResults(dir string, r *runResult) error {
	j, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := createFile(filepath.Join(dir, "results.json"), j); err != nil {
		return err
	}
	if err := createFile(filepath.Join(dir, "report.md"), []byte(markdown(r))); err != nil {
		return err
	}
	return createFile(filepath.Join(dir, "summary.md"), []byte(summaryText(r, dir)))
}

// createFile writes b to a new file at path; an existing file or link there
// is an error.
func createFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func markdown(r *runResult) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	p("# cyoda-go PostgreSQL perf run %s\n\n", r.RunID)
	p("Scenario **%s**, tier **%s**, container `%s`, %d repetitions per measurement. Cold: %s. "+
		"Other containers running on the Docker host at the start: %d.\n\n",
		r.Scenario, r.Tier, r.Container, r.Reps, r.ColdMode, r.OtherContainers)
	if d := r.Dataset; d != nil {
		p("## Dataset\n\n")
		reused := ""
		if d.Reused {
			reused = " (reused)"
		}
		p("Generated %s%s in %.0f s. %d entities per model over %v; period table: %t; mean versions %.2f; %s on disk (estimate %s).\n\n",
			d.GeneratedAt.Format(time.RFC3339), reused, d.GenerateSecs, d.Params.Entities, d.Params.Models, d.Params.EntityPeriods,
			float64(d.Stats["versionsPer1000Entities"])/1000, gib(d.DatabaseBytes), gib(d.EstimateBytes))
		p("Shape check: %d version rows and %d current rows matched the API-written sample on %d keys each, %d mismatches.\n\n",
			d.Shape.VersionPairs, d.Shape.EntityPairs, d.Shape.ProfileKeys, len(d.Shape.Mismatches))
		p("| stat | value |\n|---|---|\n")
		for _, k := range []string{"entities", "liveEntities", "versions", "deletedVersions", "recreatedEntities", "avgDocTextBytes", "avgDocStoredBytes"} {
			p("| %s | %d |\n", k, d.Stats[k])
		}
		p("\n| table | rows | heap | toast | indexes | total |\n|---|---|---|---|---|---|\n")
		for _, t := range d.Tables {
			p("| %s | %d | %s | %s | %s | %s |\n", t.Table, t.Rows, mib(t.HeapBytes), mib(t.ToastBytes), mib(t.IndexBytes), mib(t.TotalBytes))
		}
		p("\n")
	}
	if len(r.NewTenant) > 0 {
		p("New tenant: %v\n\n", r.NewTenant)
	}
	p("Settings: ")
	var keys []string
	for k, v := range r.Settings {
		keys = append(keys, k+"="+v)
	}
	sort.Strings(keys)
	p("%s\n\n", strings.Join(keys, ", "))
	for _, n := range r.Notes {
		p("> %s\n\n", n)
	}

	p("## Methods (warm, wall time of the plugin call)\n\n")
	p("An entry with a failed call is marked FAILED and has no timings: they would be the error path's.\n\n")
	p("Each entry is timed twice, both times on a fresh connection: its first calls, from call %d on (%d unrecorded calls precede them), "+
		"with custom plans forced, and its settled calls, after %d unrecorded ones, with the plans the server chooses; "+
		"`plans` says which kind those were. The settled calls are always timed second, on buffers the first ones have warmed.\n\n",
		firstUnrecorded+1, firstUnrecorded, settlingCalls)
	p("| layout | tenant | entry | first median ms | min | max | settled median ms | min | max | plans | error |\n" +
		"|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, e := range r.Results {
		if e.Failed {
			p("| %s | %s | %s | FAILED | | | | | | | %s |\n", e.Layout, e.TenantRole, e.Entry, mdEscape(trunc(e.MethodError, 120)))
			continue
		}
		p("| %s | %s | %s | %.2f | %.2f | %.2f | %.2f | %.2f | %.2f | %s | |\n", e.Layout, e.TenantRole, e.Entry,
			e.First.Ms, e.First.MinMs, e.First.MaxMs, e.MethodMs, e.MethodMinMs, e.MethodMaxMs, e.planKind())
	}
	p("\n## Statements\n\n" +
		"`median ms` is EXPLAIN ANALYZE's execution time with SERIALIZE BINARY (result rows converted as for the wire, so returned " +
		"documents are fetched from TOAST) and TIMING OFF, median of the repetitions; a cold row is one timed execution. " +
		"`plan ms` is the planning time. `hit/read` are the shared buffers of the plan's nodes, and `ser. hit/read` those of " +
		"the serialization (the documents' TOAST reads), both from the one timed execution, which also gives `ser. ms` and " +
		"`out kB` (serialization time, included in the execution time, and output volume). " +
		"`client` is the pgx-measured time of the statement inside the settled method calls (median, summed per call), and `custom/generic` how many of " +
		"its executions in them ran a custom and a generic plan. " +
		"A write's statements are replayed after its transaction committed, each after the statements the call ran before it; " +
		"a create is replayed with a fresh entity id, transaction id and unique-key value. " +
		"A plan marked `use client ms` did not replay the statement as the call ran it.\n\n")
	p("| layout | tenant | entry | # | plan | median ms | plan ms | hit/read | ser. ms | ser. hit/read | out kB | rows | client ms | custom/generic | plan summary |\n" +
		"|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, e := range r.Results {
		for _, s := range e.Statements {
			rowsFor := func(pr planResult, label string) {
				exec := fmt.Sprintf("%.3f", pr.MedianExec)
				if !pr.Analyzed {
					exec = "n/a"
				}
				ser := []string{"", "", ""}
				if z := pr.Serialization; z != nil {
					ser = []string{fmt.Sprintf("%.3f", z.TimeMs), fmt.Sprintf("%d/%d", z.SharedHit, z.SharedRead), fmt.Sprintf("%.0f", z.OutputKB)}
				}
				summary := pr.Summary
				if pr.PrefixSkipped > 0 {
					summary = fmt.Sprintf("(after %d earlier statement(s) whose replay failed) ", pr.PrefixSkipped) + summary
				}
				if pr.Error != "" {
					summary = "(" + trunc(pr.Error, 80) + ") " + summary
				}
				if pr.ReplayNote != "" {
					summary = "**" + pr.ReplayNote + "** " + summary
				}
				p("| %s | %s | %s | %d | %s | %s | %.3f | %d/%d | %s | %s | %s | %.0f | %.3f | %d/%d | %s |\n", e.Layout, e.TenantRole, e.Entry, s.Index,
					label, exec, pr.MedianPlan, pr.SharedHit, pr.SharedRead, ser[0], ser[1], ser[2], pr.Rows, s.ClientMedian, s.Custom, s.Generic,
					mdEscape(trunc(summary, 280)))
			}
			for _, pr := range s.Plans {
				rowsFor(pr, pr.Mode)
			}
			if s.Cold != nil {
				rowsFor(*s.Cold, "cold custom")
			}
		}
	}
	p("\n## SQL\n\n")
	seen := map[string]bool{}
	for _, e := range r.Results {
		for _, s := range e.Statements {
			key := e.Entry + "#" + fmt.Sprint(s.Index)
			if seen[key] {
				continue
			}
			seen[key] = true
			p("**%s #%d** (%s)\n\n```sql\n%s\n```\n\n", e.Entry, s.Index, strings.Join(s.ArgTypes, ", "), strings.TrimSpace(s.SQL))
		}
	}
	return b.String()
}

func mib(b int64) string { return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20)) }

func trunc(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

func mdEscape(s string) string { return strings.ReplaceAll(s, "|", "\\|") }
