//go:build e2e && performance

package e2e_test

import (
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestBenchmarkReport is an offline entry point for the compiled benchmark
// harness. Reuse the collector's schema and percentile estimator verbatim.
func TestBenchmarkReport(t *testing.T) {
	dir := os.Getenv("OPENSBX_REPORT_DIR")
	if dir == "" {
		t.Skip("use scripts/benchmark.sh to select a report directory")
	}
	groups, err := readBenchmarkRuns(dir)
	require.NoError(t, err)
	if previous := os.Getenv("OPENSBX_BASELINE_DIR"); previous != "" {
		base, err := readBenchmarkRuns(previous)
		require.NoError(t, err)
		diff, err := compareBenchmarks(base, groups)
		require.NoError(t, err)
		require.NoError(t, writeArtifact(dir, "comparison.md", []byte(diff)))
		t.Log("\n" + diff)
		return
	}
	var md strings.Builder
	fmt.Fprint(&md, "# OpenSBX benchmark results\n\nWarm-cache measurements unless noted. Time in milliseconds. Percentiles pool individual samples, not run averages. p95 requires 20 observations; p99 requires 1,000. HTTP latency includes failed attempts. See the methodology for scope and limitations.\n")
	for _, backend := range slices.Sorted(maps.Keys(groups)) {
		group := groups[backend]
		group.markdown(&md)
		b, err := json.MarshalIndent(group, "", "  ")
		require.NoError(t, err)
		require.NoError(t, writeArtifact(dir, backend+".json", append(b, '\n')))
		require.NoError(t, writeArtifact(dir, backend+".svg", []byte(group.chart())))
	}
	require.NoError(t, writeArtifact(dir, "README.md", []byte(md.String())))
	t.Logf("Report: %s", filepath.Join(dir, "README.md"))
}

func writeArtifact(dir, name string, b []byte) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

type benchmarkGroup struct {
	Steps         map[int]*loadCounts               `json:"load_steps,omitempty"`
	Sizes         map[string][]int64                `json:"snapshot_bytes,omitempty"`
	Transfers     map[string]int64                  `json:"transfer_bytes,omitempty"`
	Capacity      map[string][]capacityObservation  `json:"capacity,omitempty"`
	Runtime       performanceRuntimeMetadata        `json:"runtime"`
	Environment   performanceEnvironment            `json:"environment"`
	Configuration performanceRunConfiguration       `json:"configuration"`
	Dataset       performanceDataset                `json:"dataset"`
	Runs          []time.Time                       `json:"runs_utc"`
	Latency       map[string]*performanceStatistics `json:"latency"`
	Daemon        map[string]processObservation     `json:"daemon"`
	Offered       int                               `json:"offered"`
	Completed     int                               `json:"completed"`
	Dropped       int                               `json:"dropped"`
	Failed        int                               `json:"failed"`
	Timeouts      int                               `json:"timeouts"`
	Rate          float64                           `json:"completed_per_second"`
	Errors        float64                           `json:"error_percent"`
	samples       map[string][]float64
}

type loadCounts struct {
	Offered   int `json:"offered"`
	Completed int `json:"completed"`
	Dropped   int `json:"dropped"`
	Failed    int `json:"failed"`
	Timeouts  int `json:"timeouts"`
}

func readBenchmarkRuns(dir string) (map[string]*benchmarkGroup, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	groups := map[string]*benchmarkGroup{}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "opensbx-performance-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var r performanceReport
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		name := r.Runtime.Name
		if name != "docker" && name != "container" && name != "firecracker" {
			return nil, fmt.Errorf("%s: missing or invalid runtime", entry.Name())
		}
		if groups[name] == nil {
			groups[name] = &benchmarkGroup{Runtime: r.Runtime, Environment: r.Environment, Configuration: r.Configuration, Dataset: r.Dataset,
				Latency: map[string]*performanceStatistics{}, Daemon: map[string]processObservation{}, samples: map[string][]float64{}}
		}
		if err := groups[name].add(r); err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), err)
		}
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("no raw benchmark reports in %s", dir)
	}
	for _, g := range groups {
		if err := g.finish(); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

func (g *benchmarkGroup) add(r performanceReport) error {
	if r.SchemaVersion != 3 || r.TestFailed || r.HTTP == nil || r.StartedAt.IsZero() || !r.FinishedAt.After(r.StartedAt) ||
		r.Environment.BinarySHA256 == "" || r.Runtime.Digest == "" || r.Configuration.Iterations < 1 {
		return fmt.Errorf("failed, incomplete or incompatible run")
	}
	if r.Runtime != g.Runtime || r.Configuration != g.Configuration || r.Dataset != g.Dataset ||
		!reflect.DeepEqual(r.Environment, g.Environment) || slices.Contains(g.Runs, r.StartedAt) {
		return fmt.Errorf("duplicate run or inconsistent configuration, machine, image, revision or binary")
	}
	if r.HTTP.OfferedRate != float64(r.Configuration.RatePerSecond) {
		return fmt.Errorf("invalid primary load rate")
	}
	if len(g.Runs) == 0 {
		g.Steps = map[int]*loadCounts{}
		g.Capacity = map[string][]capacityObservation{}
		g.Transfers = r.TransferSizes
		g.Sizes = map[string][]int64{}
	}
	if !maps.Equal(g.Transfers, r.TransferSizes) {
		return fmt.Errorf("inconsistent transfer workloads")
	}
	for name, v := range r.SnapshotSizes {
		g.Sizes[name] = append(g.Sizes[name], v)
	}
	for label, v := range r.Capacity {
		g.Capacity[label] = append(g.Capacity[label], v)
	}
	expected := map[string]httpEndpointResult{}
	for i, load := range append([]httpLoadResult{*r.HTTP}, r.LoadSteps...) {
		prefix := "http/"
		rate := int(load.OfferedRate)
		if i != 0 {
			prefix = fmt.Sprintf("load_%d/http/", rate)
		}
		if err := validateHTTPResult(load); err != nil {
			return err
		}
		duration, err := time.ParseDuration(load.SchedulingWindow)
		if err != nil || duration <= 0 || duration > 2*time.Minute || rate < 1 || rate > 200 || float64(rate) != load.OfferedRate || load.SchedulingWindow != g.Configuration.Duration || load.CanceledArrivals != 0 ||
			len(load.Endpoints) != 5 || load.OfferedIterations != offeredArrivals(duration, rate) {
			return fmt.Errorf("invalid HTTP window")
		}
		step := g.Steps[rate]
		if step == nil {
			step = &loadCounts{}
			g.Steps[rate] = step
		}
		step.Offered += load.OfferedIterations
		step.Completed += load.AchievedIterations
		step.Dropped += load.DroppedIterations
		for _, name := range []string{"health", "sandbox_list", "sandbox_inspect", "command_history", "proxy_app"} {
			e, ok := load.Endpoints[name]
			if !ok {
				return fmt.Errorf("missing HTTP endpoint %s", name)
			}
			expected[prefix+name] = e
			step.Failed += e.HTTPFailures + e.TransportErrors
			step.Timeouts += e.Timeouts
		}
	}
	seen := map[string]bool{}
	for _, s := range r.Measurements {
		if s == nil || seen[s.Name] || s.Unit != "ms" || s.MissingCount != 0 || s.SampleCount != len(s.Values) {
			return fmt.Errorf("missing, duplicate or invalid samples")
		}
		seen[s.Name] = true
		if endpoint, ok := expected[s.Name]; ok {
			if s.SampleCount != endpoint.Requests {
				return fmt.Errorf("HTTP sample mismatch for %s", s.Name)
			}
			if s.SampleCount == 0 {
				continue
			}
		} else if len(s.Errors) > 0 || s.SampleCount == 0 {
			return fmt.Errorf("measurement errors for %s", s.Name)
		}
		stats, err := summarizePerformance(s.Values)
		if err != nil || s.Statistics == nil || *s.Statistics != *stats {
			return fmt.Errorf("inconsistent statistics for %s", s.Name)
		}
		g.samples[s.Name] = append(g.samples[s.Name], s.Values...)
	}
	for _, name := range []string{"lifecycle/create", "lifecycle/start", "lifecycle/stop", "lifecycle/restart", "lifecycle/renew", "lifecycle/delete", "exec/true", "exec/node_version", "exec/acceptance", "exec/completion", "logs/first_data", "run/first_result", "run/total"} {
		if len(g.samples[name]) != (len(g.Runs)+1)*r.Configuration.Iterations {
			return fmt.Errorf("incomplete %s", name)
		}
	}
	for name := range expected {
		if !seen[name] {
			return fmt.Errorf("missing HTTP series %s", name)
		}
	}
	if !seen["http/load"] {
		return fmt.Errorf("missing load duration")
	}
	for name, size := range r.TransferSizes {
		if size <= 0 || !seen[name] {
			return fmt.Errorf("invalid transfer workload %s", name)
		}
	}
	for label, v := range r.Capacity {
		if v.Guests <= 0 || !seen[label+"/create"] || !seen[label+"/delete"] {
			return fmt.Errorf("invalid capacity observation %s", label)
		}
	}
	main := g.Steps[g.Configuration.RatePerSecond]
	g.Offered, g.Completed, g.Dropped, g.Failed, g.Timeouts = main.Offered, main.Completed, main.Dropped, main.Failed, main.Timeouts
	g.Runs = append(g.Runs, r.StartedAt)
	if r.Phases == nil {
		r.Phases = map[string]processObservation{}
	}
	r.Phases["http"] = r.Process
	for phase, p := range r.Phases {
		if p.CPUPercent == nil || p.RSSKB == nil || p.Samples == 0 {
			continue
		}
		if len(p.CPUPercent.Values) != p.Samples || len(p.RSSKB.Values) != p.Samples {
			return fmt.Errorf("invalid %s process samples", phase)
		}
		g.samples["cpu:"+phase] = append(g.samples["cpu:"+phase], p.CPUPercent.Values...)
		g.samples["rss:"+phase] = append(g.samples["rss:"+phase], p.RSSKB.Values...)
	}
	return nil
}

func (g *benchmarkGroup) finish() error {
	switch g.Configuration.Profile {
	case "quick", "standard", "full", "stress":
		want := 5
		if g.Configuration.Profile == "quick" {
			want = 1
		}
		if len(g.Runs) != want {
			return fmt.Errorf("%s %s: expected %d runs, got %d", g.Runtime.Name, g.Configuration.Profile, want, len(g.Runs))
		}
	case "custom":
		// Direct collection has no prescribed number of repetitions.
	default:
		return fmt.Errorf("unknown benchmark profile %q", g.Configuration.Profile)
	}
	d, err := time.ParseDuration(g.Configuration.Duration)
	if err != nil || d <= 0 || g.Completed == 0 {
		return fmt.Errorf("no valid HTTP window")
	}
	g.Rate = float64(g.Completed) / (d.Seconds() * float64(len(g.Runs)))
	g.Errors = 100 * float64(g.Failed) / float64(g.Completed)
	for rate, step := range g.Steps {
		if step.Offered != len(g.Runs)*offeredArrivals(d, rate) {
			return fmt.Errorf("missing or duplicate %d/s window", rate)
		}
	}
	for name, values := range g.samples {
		stats, err := summarizePerformance(values)
		if err != nil {
			return err
		}
		if phase, ok := strings.CutPrefix(name, "cpu:"); ok {
			cpu, rss := summarizeResources(values), summarizeResources(g.samples["rss:"+phase])
			if cpu == nil || rss == nil {
				return fmt.Errorf("invalid process observations")
			}
			cpu.Values, rss.Values = nil, nil
			g.Daemon[phase] = processObservation{CPUPercent: cpu, RSSKB: rss, Samples: len(values), Scope: "daemon only", Method: "ps, one-second intervals"}
		} else if !strings.HasPrefix(name, "rss:") {
			g.Latency[name] = stats
		}
	}
	for label, items := range g.Capacity {
		if len(items) != len(g.Runs) || g.Latency[label+"/create"].P50MS <= 0 || g.Latency[label+"/delete"].P50MS <= 0 {
			return fmt.Errorf("invalid batch results for %s", label)
		}
	}
	for name := range g.Transfers {
		if g.Latency[name].P50MS <= 0 {
			return fmt.Errorf("invalid transfer timing for %s", name)
		}
	}
	return nil
}

func sameMachine(a, b performanceEnvironment) bool {
	a.BinarySHA256, b.BinarySHA256 = "", ""
	a.Revision, b.Revision = "", ""
	a.Dirty, b.Dirty = nil, nil
	return a == b
}

func (g *benchmarkGroup) markdown(md *strings.Builder) {
	r, e, c := g.Runtime, g.Environment, g.Configuration
	state := "unknown working tree"
	if e.Dirty != nil {
		state = "clean"
		if *e.Dirty {
			state = "local changes"
		}
	}
	title := "Docker " + r.Version
	if r.Name == "container" {
		title = "Apple Container " + strings.TrimPrefix(r.Version, "container CLI version ")
	} else if r.Name == "firecracker" {
		title = "Firecracker " + strings.TrimPrefix(r.Version, "Firecracker ")
	}
	fmt.Fprintf(md, "\n## %s\n\n%s · %s %s/%s · %d logical CPUs · %.1f GiB RAM · %s\n\n", title, e.CPU, e.OS, e.OSVersion, e.Architecture, e.LogicalCPUs, float64(e.MemoryBytes)/(1<<30), e.GoVersion)
	fmt.Fprintf(md, "- Revision `%s` (%s), binary SHA-256 `%s`.\n- `%s` · `%s`.\n", e.Revision, state, e.BinarySHA256, r.SourceImage, r.Digest)
	if e.RuntimeLimits != "" {
		fmt.Fprintf(md, "- Runtime capacity: %s.\n", e.RuntimeLimits)
	}
	fmt.Fprintf(md, "- `%s`: runs: %d · iterations per run: %d · warm-ups: %d · %d CPU / %d MiB per sandbox.\n", c.Profile, len(g.Runs), c.Iterations, c.Warmups, g.Dataset.SandboxCPUs, g.Dataset.SandboxMemoryMiB)
	fmt.Fprintf(md, "- Mixed HTTP: %d requests/s for %s per run, %d offered, %d completed (%.2f/s), %d dropped, %d failed (%.2f%%), %d timeouts included in failures.\n\n", c.RatePerSecond, c.Duration, g.Offered, g.Completed, g.Rate, g.Dropped, g.Failed, g.Errors, g.Timeouts)
	fmt.Fprintf(md, "![Latency and resource measurements](%s.svg)\n\n", r.Name)
	fmt.Fprint(md, "| Operation | n | Min | Mean | p50 | p95 | p99 | Max | Std dev |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, name := range slices.Sorted(maps.Keys(g.Latency)) {
		s := g.Latency[name]
		p95, p99 := "—", "—"
		if s.Count >= 20 {
			p95 = fmt.Sprintf("%.3f", s.P95MS)
		}
		if s.Count >= 1000 {
			p99 = fmt.Sprintf("%.3f", s.P99MS)
		}
		fmt.Fprintf(md, "| `%s` | %d | %.3f | %.3f | %.3f | %s | %s | %.3f | %.3f |\n", name, s.Count, s.MinMS, s.MeanMS, s.P50MS, p95, p99, s.MaxMS, s.StdDevMS)
	}
	fmt.Fprint(md, "\n### Daemon only\n\nOne-second `ps` samples; excludes the runtime and guests. Unavailable phases are omitted. Peak is the largest observed sample.\n\n| Phase | n | Median CPU % | Median RSS MiB | Peak RSS MiB |\n|---|---:|---:|---:|---:|\n")
	for _, phase := range slices.Sorted(maps.Keys(g.Daemon)) {
		p := g.Daemon[phase]
		fmt.Fprintf(md, "| %s | %d | %.2f | %.2f | %.2f |\n", phase, p.Samples, p.CPUPercent.P50, p.RSSKB.P50/1024, p.RSSKB.Max/1024)
	}
	g.extendedMarkdown(md)
}

func (g *benchmarkGroup) extendedMarkdown(md *strings.Builder) {
	if len(g.Steps) > 1 {
		d, _ := time.ParseDuration(g.Configuration.Duration)
		fmt.Fprint(md, "\n### HTTP ramp\n\n| Target/s | Completed/s | Dropped | Failed | Timeouts |\n|---:|---:|---:|---:|---:|\n")
		for _, rate := range slices.Sorted(maps.Keys(g.Steps)) {
			c := g.Steps[rate]
			fmt.Fprintf(md, "| %d | %.2f | %d | %d | %d |\n", rate, float64(c.Completed)/(d.Seconds()*float64(len(g.Runs))), c.Dropped, c.Failed, c.Timeouts)
		}
	}
	if len(g.Capacity) > 0 {
		fmt.Fprint(md, "\n### Concurrent batches\n\nMean of staggered guest observations and logical execution state sizes. Throughput uses median batch duration.\n\n| Guests | Creates/s | Deletes/s | Guest CPU sum % | Guest MiB | State MiB |\n|---:|---:|---:|---:|---:|---:|\n")
		for _, name := range slices.Sorted(maps.Keys(g.Capacity)) {
			values := g.Capacity[name]
			n := float64(len(values))
			var cpu, mem, disk float64
			for _, v := range values {
				cpu += v.GuestCPU
				mem += float64(v.GuestBytes)
				disk += float64(v.StateBytes)
			}
			count := values[0].Guests
			fmt.Fprintf(md, "| %d | %.2f | %.2f | %.2f | %.2f | %.2f |\n", count, float64(count)*1000/g.Latency[name+"/create"].P50MS, float64(count)*1000/g.Latency[name+"/delete"].P50MS, cpu/n, mem/n/(1<<20), disk/n/(1<<20))
		}
	}
	if len(g.Transfers) > 0 {
		fmt.Fprint(md, "\n### File throughput\n\n| Operation | Payload bytes | MiB/s at median latency |\n|---|---:|---:|\n")
		for _, name := range slices.Sorted(maps.Keys(g.Transfers)) {
			size := g.Transfers[name]
			fmt.Fprintf(md, "| `%s` | %d | %.2f |\n", name, size, float64(size)*1000/(1<<20)/g.Latency[name].P50MS)
		}
	}
	if len(g.Sizes) > 0 {
		fmt.Fprint(md, "\n### Snapshot storage\n\n| Added data | Mean stored MiB |\n|---|---:|\n")
		for _, label := range slices.Sorted(maps.Keys(g.Sizes)) {
			var total int64
			for _, size := range g.Sizes[label] {
				total += size
			}
			fmt.Fprintf(md, "| %s | %.2f |\n", label, float64(total)/float64(len(g.Sizes[label]))/(1<<20))
		}
	}
}
func (g *benchmarkGroup) chart() string {
	var body strings.Builder
	y := 4
	panel := func(title string, labels []string, value func(string) float64) {
		if len(labels) == 0 {
			return
		}
		var peak float64
		for _, label := range labels {
			peak = max(peak, value(label))
		}
		if peak <= 0 {
			return
		}
		y += 32
		fmt.Fprintf(&body, "<text x=\"20\" y=\"%d\" font-size=\"16\" font-weight=\"bold\">%s · %s</text>\n", y, html.EscapeString(g.Runtime.Name), title)
		for _, label := range labels {
			y += 26
			v := value(label)
			fmt.Fprintf(&body, `<text x="20" y="%d">%s</text><rect x="240" y="%d" width="%.3f" height="14" fill="#087f78"/><text x="735" y="%d" text-anchor="end">%.2f</text>`+"\n", y, html.EscapeString(label), y-12, v*400/peak, y, v)
		}
		y += 10
	}
	latency := func(label string) float64 { return g.Latency[label].P50MS }
	panel("Lifecycle · p50 ms", []string{"lifecycle/create", "run/first_result", "run/total", "lifecycle/stop", "lifecycle/restart"}, latency)
	panel("Warm sandbox · p50 ms", []string{"exec/true", "exec/node_version", "lifecycle/start", "lifecycle/renew", "lifecycle/delete"}, latency)
	panel("Daemon RSS · p50 MiB", slices.Sorted(maps.Keys(g.Daemon)), func(label string) float64 { return g.Daemon[label].RSSKB.P50 / 1024 })
	if len(g.Steps) > 1 {
		d, _ := time.ParseDuration(g.Configuration.Duration)
		var labels []string
		rates := map[string]float64{}
		for _, rate := range slices.Sorted(maps.Keys(g.Steps)) {
			label := fmt.Sprintf("target %d/s", rate)
			labels = append(labels, label)
			rates[label] = float64(g.Steps[rate].Completed) / (d.Seconds() * float64(len(g.Runs)))
		}
		panel("HTTP · completed requests/s", labels, func(label string) float64 { return rates[label] })
	}
	panel("Concurrent batches · creates/s", slices.Sorted(maps.Keys(g.Capacity)), func(label string) float64 {
		return float64(g.Capacity[label][0].Guests) * 1000 / latency(label+"/create")
	})
	var agent []string
	for _, name := range slices.Sorted(maps.Keys(g.Latency)) {
		if strings.HasPrefix(name, "agent/execute/") || strings.HasPrefix(name, "agent/reuse/") {
			agent = append(agent, name)
		}
	}
	panel("Fresh vs. restored workspace · p50 ms", agent, latency)
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 760 %d" font-family="sans-serif" font-size="14" fill="#172b3c"><rect width="100%%" height="100%%" fill="#f7fafc" rx="10"/>`+"\n%s</svg>\n", y+16, body.String())
}

func compareBenchmarks(base, current map[string]*benchmarkGroup) (string, error) {
	var md strings.Builder
	fmt.Fprintln(&md, "# OpenSBX changes\n\nPositive latency and memory deltas are slower or larger. Thresholds are advisory.")
	for _, name := range slices.Sorted(maps.Keys(current)) {
		a, b := base[name], current[name]
		if a == nil || a.Runtime != b.Runtime || a.Configuration != b.Configuration || a.Dataset != b.Dataset || !sameMachine(a.Environment, b.Environment) || len(a.Runs) != len(b.Runs) {
			return "", fmt.Errorf("no matching baseline for %s", name)
		}
		if !maps.Equal(a.Transfers, b.Transfers) {
			return "", fmt.Errorf("different transfer payloads for %s", name)
		}
		if len(a.Steps) != len(b.Steps) {
			return "", fmt.Errorf("different HTTP load steps for %s", name)
		}
		for rate, step := range b.Steps {
			old := a.Steps[rate]
			if old == nil || old.Failed+step.Failed+old.Dropped+step.Dropped > 0 {
				return "", fmt.Errorf("cannot compare degraded or unmatched HTTP runs for %s at %d/s", name, rate)
			}
		}
		for metric, previous := range a.Latency {
			if metric == "lifecycle/first_materialization" {
				continue
			}
			if next := b.Latency[metric]; next == nil || next.Count != previous.Count {
				return "", fmt.Errorf("unmatched measurement %s for %s", metric, name)
			}
		}
		fmt.Fprintf(&md, "\n## %s: `%s` → `%s`\n\n| Metric | Before | After | Change | Signal |\n|---|---:|---:|---:|---|\n", name, a.Environment.Revision, b.Environment.Revision)
		row := func(label string, before, after, critical float64, higherBetter bool) {
			if before <= 0 {
				return
			}
			delta := (after/before - 1) * 100
			regression := delta
			if higherBetter {
				regression = -delta
			}
			signal := "—"
			if regression >= critical {
				signal = "critical"
			} else if regression >= 10 {
				signal = "warning"
			}
			fmt.Fprintf(&md, "| `%s` | %.3f | %.3f | %+.1f%% | %s |\n", label, before, after, delta, signal)
		}
		for _, metric := range slices.Sorted(maps.Keys(b.Latency)) {
			x, y := a.Latency[metric], b.Latency[metric]
			if metric == "lifecycle/first_materialization" && (x == nil || x.Count != y.Count) {
				continue
			}
			if x == nil {
				return "", fmt.Errorf("unmatched measurement %s for %s", metric, name)
			}
			if strings.HasSuffix(metric, "http/load") {
				continue
			}
			row(metric+" p50 ms", x.P50MS, y.P50MS, 25, false)
			if x.Count >= 20 {
				row(metric+" p95 ms", x.P95MS, y.P95MS, 25, false)
			}
		}
		for _, phase := range slices.Sorted(maps.Keys(b.Daemon)) {
			if x, ok := a.Daemon[phase]; ok {
				row(phase+" RSS p50 MiB", x.RSSKB.P50/1024, b.Daemon[phase].RSSKB.P50/1024, 20, false)
			}
		}
		row("HTTP requests/s", a.Rate, b.Rate, 20, true)
	}
	return md.String(), nil
}
