//go:build perf

package perf

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// buildInfo is the source the harness was built from.
type buildInfo struct {
	Commit string `json:"commit"`
	Dirty  bool   `json:"dirty"` // the work tree had uncommitted changes
}

// The summary's metadata lines fit summaryWidth columns: a value starts at
// summaryIndent, after its label, and wraps there.
const (
	summaryWidth  = 120
	summaryIndent = 13
)

// summaryText is summary.md: the run's metadata and each entry's warm method
// time per layout, short enough for a terminal. Plans, buffers and SQL stay
// in report.md; it ends with the paths of report.md and results.json.
func summaryText(r *runResult, dir string) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	field := func(name, format string, a ...any) {
		for i, line := range wrapWords(fmt.Sprintf(format, a...), summaryWidth-summaryIndent) {
			if i > 0 {
				name = ""
			}
			p("%-*s%s\n", summaryIndent, name, line)
		}
	}

	p("cyoda-go PostgreSQL perf run %s\n\n", r.RunID)
	if bi := r.Build; bi != nil {
		state := "clean work tree"
		if bi.Dirty {
			state = "uncommitted changes"
		}
		field("build", "%s (%s)", shortCommit(bi.Commit), state)
	}
	field("run", "scenario %s, tier %s, %d repetitions, container %s", r.Scenario, r.Tier, r.Reps, r.Container)
	field("cold", "%s", r.ColdMode)
	field("docker host", "%d other containers running at the start", r.OtherContainers)
	if v := r.Settings["server_version"]; v != "" {
		field("server", "PostgreSQL %s", v)
	}
	if d := r.Dataset; d != nil {
		field("dataset", "%d entities per model, %d models (%s)", d.Params.Entities, len(d.Params.Models),
			strings.Join(d.Params.Models, ", "))
		field("", "%d live entities, %d versions, %s on disk", d.Stats["liveEntities"], d.Stats["versions"],
			gib(d.DatabaseBytes))
		mode := "without"
		if d.Params.EntityPeriods {
			mode = "with"
		}
		field("", "installed %s the period table", mode)
		origin := fmt.Sprintf("generated in %.0f s", d.GenerateSecs)
		if d.Reused {
			origin = fmt.Sprintf("reused (generated %s in %.0f s)", d.GeneratedAt.Format(time.RFC3339), d.GenerateSecs)
		}
		field("", "%s", origin)
		field("", "shape check: %d mismatches (%d version rows, %d current rows, %d keys each)",
			len(d.Shape.Mismatches), d.Shape.VersionPairs, d.Shape.EntityPairs, d.Shape.ProfileKeys)
	}
	if len(r.NewTenant) > 0 {
		field("new tenant", "%v entities per model, loaded with its statistics unsampled", r.NewTenant["entitiesPerModel"])
	}
	for i, l := range r.Layouts {
		name := ""
		if i == 0 {
			name = "layouts"
		}
		if l.Overlay == "" {
			field(name, "%s", l.Name)
			continue
		}
		after := "stays applied"
		if l.Down != "" {
			after = "reverted by " + filepath.Base(l.Down)
		}
		field(name, "%s: %s applied in %.1f s, %s", l.Name, filepath.Base(l.Overlay), l.ApplySec, after)
	}

	p("\nWall time of the plugin call in ms, warm: median (min-max). First calls: a connection's\n"+
		"calls from call %d on (%d unrecorded calls precede them), custom plans forced. Settled: another\n"+
		"connection's calls from call %d on (%d unrecorded), with the plans the server chose; always timed\n"+
		"second, on buffers the first calls have warmed.\n",
		firstUnrecorded+1, firstUnrecorded, settlingCalls+1, settlingCalls)
	if len(r.Layouts) > 1 {
		p("Ratio: the layout's median over %s's.\n", r.Layouts[0].Name)
	}
	for _, role := range tenantRoles(r.Results) {
		p("\ntenant %s\n\n", role)
		p("%s", timingTable(r, role, "first calls", func(e entryResult) (timing, string) { return e.First, "" }))
		p("\n%s", timingTable(r, role, "settled", func(e entryResult) (timing, string) {
			return timing{Ms: e.MethodMs, MinMs: e.MethodMinMs, MaxMs: e.MethodMaxMs}, e.planKind()
		}))
	}

	var failed []string
	for _, e := range r.Results {
		if e.Failed {
			failed = append(failed, fmt.Sprintf("FAILED %s/%s %s: %s", e.Layout, e.TenantRole, e.Entry, trunc(e.MethodError, 80)))
		}
	}
	if len(failed) > 0 {
		p("\n%s\n", strings.Join(failed, "\n"))
	}
	p("\nreport:  %s\nresults: %s\n", filepath.Join(dir, "report.md"), filepath.Join(dir, "results.json"))
	return b.String()
}

// timingTable is one tenant's rows under title: an entry each and a column per
// layout with the time get returns and its note; each layout after the first is
// followed by the ratio of its median to the first layout's.
func timingTable(r *runResult, role, title string, get func(entryResult) (timing, string)) string {
	type key struct{ layout, entry string }
	byKey := map[key]entryResult{}
	var entries []string
	for _, e := range r.Results {
		if e.TenantRole != role {
			continue
		}
		if k := (key{e.Layout, e.Entry}); !hasKey(byKey, k) {
			byKey[k] = e
		}
		if !slices.Contains(entries, e.Entry) {
			entries = append(entries, e.Entry)
		}
	}
	header := []string{title}
	for i, l := range r.Layouts {
		header = append(header, l.Name)
		if i > 0 {
			header = append(header, "ratio")
		}
	}
	rows := [][]string{header}
	for _, entry := range entries {
		row := []string{entry}
		base, hasBase := byKey[key{r.Layouts[0].Name, entry}]
		for i, l := range r.Layouts {
			e, ok := byKey[key{l.Name, entry}]
			switch {
			case !ok:
				row = append(row, "")
			case e.Failed:
				row = append(row, "FAILED")
			default:
				t, note := get(e)
				row = append(row, strings.TrimSpace(fmt.Sprintf("%.2f (%.2f-%.2f) %s", t.Ms, t.MinMs, t.MaxMs, note)))
			}
			if i == 0 {
				continue
			}
			t, _ := get(e)
			b, _ := get(base)
			if !ok || !hasBase || e.Failed || base.Failed || b.Ms <= 0 {
				row = append(row, "")
				continue
			}
			row = append(row, fmt.Sprintf("%.2f", t.Ms/b.Ms))
		}
		rows = append(rows, row)
	}
	widths := make([]int, len(header))
	for _, row := range rows {
		for i, c := range row {
			widths[i] = max(widths[i], len(c))
		}
	}
	var b strings.Builder
	for _, row := range rows {
		var line strings.Builder
		for i, c := range row {
			if i > 0 {
				line.WriteString("  ")
			}
			fmt.Fprintf(&line, "%-*s", widths[i], c)
		}
		b.WriteString(strings.TrimRight(line.String(), " "))
		b.WriteString("\n")
	}
	return b.String()
}

// tenantRoles are the measured tenants' roles in the order they were measured.
func tenantRoles(results []entryResult) []string {
	var roles []string
	for _, e := range results {
		if !slices.Contains(roles, e.TenantRole) {
			roles = append(roles, e.TenantRole)
		}
	}
	return roles
}

// wrapWords breaks s at spaces into lines of at most width runes; a word
// longer than width is a line of its own.
func wrapWords(s string, width int) []string {
	var lines []string
	line := ""
	for _, w := range strings.Fields(s) {
		switch {
		case line == "":
			line = w
		case len([]rune(line))+1+len([]rune(w)) <= width:
			line += " " + w
		default:
			lines = append(lines, line)
			line = w
		}
	}
	return append(lines, line)
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

// readBuild returns the commit of the git work tree at dir and whether it had
// uncommitted changes (as go build's vcs.modified counts them: any entry git
// status lists), or nil when git cannot tell. go test does not stamp a test
// binary with its VCS state, so git is asked, once per run.
func readBuild(ctx context.Context, dir string) *buildInfo {
	head, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return nil
	}
	status, err := exec.CommandContext(ctx, "git", "-C", dir, "status", "--porcelain").Output()
	if err != nil {
		return nil
	}
	return &buildInfo{Commit: strings.TrimSpace(string(head)), Dirty: len(bytes.TrimSpace(status)) > 0}
}
