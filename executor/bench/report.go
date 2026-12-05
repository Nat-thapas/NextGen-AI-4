package main

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
)

const mib = 1 << 20

func fmtRate(x float64) string {
	if x >= 30 {
		return fmt.Sprintf("%.0f", x)
	}
	return fmt.Sprintf("%.1f", x)
}

func fmtSec(x float64) string {
	switch {
	case x == 0:
		return "0"
	case x < 0.1:
		return fmt.Sprintf("%.3f", x)
	default:
		return fmt.Sprintf("%.2f", x)
	}
}

func fmtMiB(x float64) string { return fmt.Sprintf("%.0f", x/mib) }

func oneLine(r *Result) string {
	if r.Suite == suiteThroughput {
		return fmt.Sprintf("%7s req/s  p50 %6ss  cpu/case %6ss  mem/case %4s MiB", fmtRate(r.ReqPerSec),
			fmtSec(r.LatencyP50), fmtSec(r.CaseCPUMean), fmtMiB(r.CaseMemMean))
	}
	return fmt.Sprintf("p50 %6ss  min %6ss  cpu/case %6ss  mem/case %4s MiB", fmtSec(r.LatencyP50),
		fmtSec(r.LatencyMin), fmtSec(r.CaseCPUMean), fmtMiB(r.CaseMemMean))
}

func printHeader(res *Results) {
	m := res.Meta
	fmt.Printf("\nexecutor benchmark, %s; %s target %s; Python %s; scale %g\n",
		m.Time.Format("2006-01-02 15:04 UTC"), m.TargetKind, m.Target, m.Version, m.Scale)
	if m.Server != nil {
		dirty := ""
		if m.GitDirty {
			dirty = " (uncommitted changes)"
		}
		fmt.Printf("server: %s; commit %s%s\n", m.Server, m.GitCommit, dirty)
	} else {
		fmt.Printf("server: unknown (remote); client: %s\n", m.Client)
	}
	if len(m.ComposeEnv) > 0 {
		fmt.Printf("compose environment: %s\n", strings.Join(m.ComposeEnv, " "))
	}
	if m.Note != "" {
		fmt.Printf("note: %s\n", m.Note)
	}
}

func (m Machine) String() string {
	return fmt.Sprintf("%s, %d CPUs, kernel %s", m.CPU, m.CPUs, m.Kernel)
}

// describe sums up a run's configuration in one line.
func (run *Run) describe() string {
	parts := []string{"fork servers " + run.ForkServers}
	if len(run.Env) > 0 {
		parts = append([]string{strings.Join(run.Env, " ")}, parts...)
	}
	if run.InputFileMode != "" {
		parts = append(parts, "input files "+run.InputFileMode)
	}
	if run.ExecLimit != "" {
		parts = append(parts, "CONCURRENT_EXEC_LIMIT="+run.ExecLimit)
	}
	if run.HealthRTT > 0 {
		parts = append(parts, fmt.Sprintf("/health round trip %.2f ms", run.HealthRTT*1000))
	}
	return strings.Join(parts, "; ")
}

func printTables(res *Results) {
	printHeader(res)
	for _, run := range res.Runs {
		fmt.Printf("\n## run %s: %s\n", run.Label, run.describe())
		for _, suite := range []string{suiteThroughput, suiteLatency} {
			var rows []*Result
			for _, r := range run.Results {
				if r.Suite == suite {
					rows = append(rows, r)
				}
			}
			if len(rows) == 0 {
				continue
			}
			fmt.Println()
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
			if suite == suiteThroughput {
				fmt.Fprintln(w, "throughput\tclients\treq/s\tcases/s\tp50 s\tp90 s\tcpu/case s\tmem/case MiB\tbad\tfailed\t")
				for _, r := range rows {
					fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t\n", r.Workload+"/"+r.Level, r.Clients,
						fmtRate(r.ReqPerSec), fmtRate(r.CasesPerSec), fmtSec(r.LatencyP50), fmtSec(r.LatencyP90),
						fmtSec(r.CaseCPUMean), fmtMiB(r.CaseMemMean), r.BadCases, r.FailedReqs)
				}
			} else {
				fmt.Fprintln(w, "latency\tcases\treqs\tmin s\tp50 s\tp90 s\tcpu/case s\tmem/case MiB\tbad\tfailed\t")
				for _, r := range rows {
					fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t\n", r.Workload+"/"+r.Level, r.Cases,
						r.Requests, fmtSec(r.LatencyMin), fmtSec(r.LatencyP50), fmtSec(r.LatencyP90),
						fmtSec(r.CaseCPUMean), fmtMiB(r.CaseMemMean), r.BadCases, r.FailedReqs)
				}
			}
			w.Flush()
		}
	}
}

// printMarkdown prints one table per suite, with one row per scenario and
// the runs' values joined with " → " when there are several (e.g. two
// -config runs).
func printMarkdown(res *Results) {
	if len(res.Runs) == 0 {
		return
	}
	var labels []string
	for _, run := range res.Runs {
		labels = append(labels, run.Label)
	}
	suffix := ""
	if len(labels) > 1 {
		suffix = ", " + strings.Join(labels, " → ")
	}
	first := res.Runs[0].Results
	join := func(name string, f func(*Result) string) string {
		var vals []string
		for _, run := range res.Runs {
			v := "—"
			for _, r := range run.Results {
				if r.Name == name {
					v = f(r)
				}
			}
			vals = append(vals, v)
		}
		return strings.Join(vals, " → ")
	}
	for _, suite := range []string{suiteThroughput, suiteLatency} {
		started := false
		prev := ""
		for _, r := range first {
			if r.Suite != suite {
				continue
			}
			if !started {
				started = true
				fmt.Printf("\n<!-- %s suite, runs %s -->\n", suite, strings.Join(labels, " → "))
				if suite == suiteThroughput {
					fmt.Printf("| Set | Level | Requests/s%s | CPU time per case%s | Memory per case%s |\n",
						suffix, suffix, suffix)
				} else {
					fmt.Printf("| Request | Level | Response time%s | CPU time per case%s | Memory per case%s |\n",
						suffix, suffix, suffix)
				}
				fmt.Println("|---|---|---|---|---|")
			}
			set := strings.ReplaceAll(r.Workload, "-", " ")
			if suite == suiteLatency {
				set = r.Desc
			}
			if set == prev {
				set = ""
			} else {
				prev = set
			}
			cpu := join(r.Name, func(r *Result) string { return fmtSec(r.CaseCPUMean) }) + " s"
			if r.Workload == "simple-unit" && r.Level == "low" || r.Workload == "single-unit" && r.Level == "low" {
				cpu = "—" // low reports pytest's wall-clock duration, not CPU time
			}
			mem := join(r.Name, func(r *Result) string { return fmtMiB(r.CaseMemMean) }) + " MiB"
			if suite == suiteThroughput {
				fmt.Printf("| %s | `%s` | %s | %s | %s |\n", set, r.Level,
					join(r.Name, func(r *Result) string { return fmtRate(r.ReqPerSec) }), cpu, mem)
			} else {
				fmt.Printf("| %s | `%s` | %s s | %s | %s |\n", set, r.Level,
					join(r.Name, func(r *Result) string { return fmtSec(r.LatencyP50) }), cpu, mem)
			}
		}
	}
}

// printComparison compares each scenario with the same one in base, in the run
// with the same label (or the only run, if both have one).
func printComparison(base, cur *Results) {
	b, c := base.Meta, cur.Meta
	commit := ""
	if b.GitCommit != "" {
		commit = ", commit " + b.GitCommit
	}
	fmt.Printf("\n# comparison with the run of %s%s\n", b.Time.Format("2006-01-02 15:04 UTC"), commit)
	var diffs []string
	if b.Scale != c.Scale {
		diffs = append(diffs, fmt.Sprintf("scale %g vs %g", b.Scale, c.Scale))
	}
	if b.TargetKind != c.TargetKind || (c.TargetKind == targetRemote && b.Target != c.Target) {
		diffs = append(diffs, fmt.Sprintf("target %s %s vs %s %s", b.TargetKind, b.Target, c.TargetKind, c.Target))
	}
	if b.Server != nil && c.Server != nil && *b.Server != *c.Server {
		diffs = append(diffs, fmt.Sprintf("server %s vs %s", b.Server, c.Server))
	}
	if b.Version != c.Version {
		diffs = append(diffs, fmt.Sprintf("Python %s vs %s", b.Version, c.Version))
	}
	if len(diffs) > 0 {
		fmt.Printf("warning: different setup: %s\n", strings.Join(diffs, "; "))
	}
	for _, run := range cur.Runs {
		var baseRun *Run
		for i := range base.Runs {
			if base.Runs[i].Label == run.Label || len(base.Runs) == 1 && len(cur.Runs) == 1 {
				baseRun = &base.Runs[i]
			}
		}
		if baseRun == nil {
			fmt.Printf("\n(no baseline run labelled %s)\n", run.Label)
			continue
		}
		old := map[string]*Result{}
		for _, r := range baseRun.Results {
			old[r.Name] = r
		}
		fmt.Printf("\n## run %s vs %s (+ is better)\n", run.Label, baseRun.Label)
		if d1, d2 := baseRun.describe(), run.describe(); stripRTT(d1) != stripRTT(d2) {
			fmt.Printf("warning: different configuration:\n  before: %s\n  after:  %s\n", d1, d2)
		}
		if d := run.HealthRTT - baseRun.HealthRTT; d > 0.002 || d < -0.002 {
			fmt.Printf("warning: the /health round trip changed from %.2f to %.2f ms; response times include it\n",
				baseRun.HealthRTT*1000, run.HealthRTT*1000)
		}
		fmt.Println()
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
		fmt.Fprintln(w, "scenario\tmetric\tbefore\tafter\tchange\tcpu/case before\tafter\tchange\t")
		for _, r := range run.Results {
			o := old[r.Name]
			if o == nil {
				continue
			}
			metric, before, after, better := "p50 s", o.LatencyP50, r.LatencyP50, -1.0
			if r.Suite == suiteThroughput {
				metric, before, after, better = "req/s", o.ReqPerSec, r.ReqPerSec, 1
			}
			fmt.Fprintf(w, "%s\t%s\t%.3g\t%.3g\t%s\t%s\t%s\t%s\t\n", r.Name, metric, before, after,
				change(before, after, better), fmtSec(o.CaseCPUMean), fmtSec(r.CaseCPUMean),
				change(o.CaseCPUMean, r.CaseCPUMean, -1))
		}
		w.Flush()
	}
}

// change formats the relative change from a to b, signed so that + is better
// (better = 1: higher is better, -1: lower is better).
func change(a, b, better float64) string {
	if a == 0 {
		return "—"
	}
	return fmt.Sprintf("%+.1f%%", better*(b-a)/a*100)
}

func stripRTT(desc string) string {
	if i := strings.Index(desc, "; /health round trip"); i >= 0 {
		return desc[:i]
	}
	return desc
}
