//go:build e2e && performance

package e2e_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func sampleRun(t *testing.T, when time.Time, values ...float64) performanceReport {
	t.Helper()
	r := performanceReport{
		SchemaVersion: 3, StartedAt: when, FinishedAt: when.Add(time.Minute),
		Runtime:       performanceRuntimeMetadata{Name: "docker", Digest: "fixture"},
		Environment:   performanceEnvironment{BinarySHA256: "fixture", Revision: "v1"},
		Configuration: performanceRunConfiguration{Profile: "custom", RatePerSecond: 5, Duration: "1s", Iterations: len(values)},
		HTTP:          &httpLoadResult{OfferedRate: 5, OfferedIterations: 5, AchievedIterations: 5, SchedulingWindow: "1s", Endpoints: map[string]httpEndpointResult{}},
	}
	for _, op := range []string{"lifecycle/create", "lifecycle/start", "lifecycle/stop", "lifecycle/restart", "lifecycle/renew", "lifecycle/delete", "exec/true", "exec/node_version", "exec/acceptance", "exec/completion", "logs/first_data", "run/first_result", "run/total"} {
		for _, ms := range values {
			r.record(op, "fixture", time.Duration(ms*float64(time.Millisecond)))
		}
	}
	r.record("http/load", "fixture", time.Second)
	for _, route := range []string{"health", "sandbox_list", "sandbox_inspect", "command_history", "proxy_app"} {
		latency, err := summarizePerformance([]float64{1})
		require.NoError(t, err)
		r.HTTP.Endpoints[route] = httpEndpointResult{Requests: 1, HTTPSuccesses: 1, Latency: latency, samples: []float64{1}}
	}
	appendHTTPMetrics(&r, *r.HTTP)
	return r
}

func TestPerformancePooledReport(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	a, b := sampleRun(t, now, 1, 1, 100), sampleRun(t, now.Add(time.Hour), 2, 3, 4)
	require.NoError(t, writePerformanceReport(filepath.Join(dir, "opensbx-performance-a.json"), &a))
	require.NoError(t, writePerformanceReport(filepath.Join(dir, "opensbx-performance-b.json"), &b))
	groups, err := readBenchmarkRuns(dir)
	require.NoError(t, err)
	stats := groups["docker"].Latency["run/first_result"]
	require.Equal(t, 6, stats.Count)
	require.Equal(t, 2.5, stats.P50MS, "pool individual values instead of averaging medians")
	require.InDelta(t, 76, stats.P95MS, 1e-6)
	require.Equal(t, 10, groups["docker"].Completed)
	var md strings.Builder
	groups["docker"].markdown(&md)
	require.Contains(t, md.String(), "2.500 | — | —")
	_, err = compareBenchmarks(groups, groups)
	require.NoError(t, err)
	b.Environment.Revision = "v2"
	dir2 := t.TempDir()
	require.NoError(t, writePerformanceReport(filepath.Join(dir2, "opensbx-performance-b.json"), &b))
	other, err := readBenchmarkRuns(dir2)
	require.NoError(t, err)
	_, err = compareBenchmarks(groups, other)
	require.Error(t, err, "different repetition counts must not be compared")
}

func TestPerformanceReportRejectsPartialStandardSeries(t *testing.T) {
	dir := t.TempDir()
	run := sampleRun(t, time.Now(), 10)
	run.Configuration.Profile = "standard"
	require.NoError(t, writePerformanceReport(filepath.Join(dir, "opensbx-performance-1.json"), &run))
	_, err := readBenchmarkRuns(dir)
	require.ErrorContains(t, err, "expected 5 runs, got 1")
}

func TestPerformanceReportRejectsInvalidEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*performanceReport)
	}{
		{"failed_cleanup", func(r *performanceReport) { r.TestFailed = true }},
		{"missing_sample", func(r *performanceReport) { r.Measurements[0].Values = nil }},
		{"invalid_sample", func(r *performanceReport) { r.Measurements[0].Values[0] = -1 }},
		{"missing_measurement", func(r *performanceReport) { r.Measurements = r.Measurements[1:] }},
		{"different_image", func(r *performanceReport) { r.Runtime.Digest = "unrelated" }},
		{"different_binary", func(r *performanceReport) { r.Environment.BinarySHA256 = "other" }},
		{"different_working_tree", func(r *performanceReport) { r.Environment.Dirty = new(true) }},
		{"different_host", func(r *performanceReport) { r.Environment.LogicalCPUs++ }},
		{"different_rate", func(r *performanceReport) { r.Configuration.RatePerSecond++ }},
		{"missing_route", func(r *performanceReport) { delete(r.HTTP.Endpoints, "health") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			first := sampleRun(t, time.Now(), 10)
			require.NoError(t, writePerformanceReport(filepath.Join(dir, "opensbx-performance-1.json"), &first))
			other := sampleRun(t, time.Now().Add(time.Hour), 10)
			for _, s := range other.Measurements {
				require.NoError(t, s.finalize())
			}
			tc.change(&other)
			data, err := json.Marshal(other)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "opensbx-performance-2.json"), data, 0600))
			_, err = readBenchmarkRuns(dir)
			require.Error(t, err)
		})
	}
}

func TestPerformanceProfilesAndComparison(t *testing.T) {
	s, err := parsePerformanceSettings(map[string]string{"OPENSBX_PERF_PROFILE": "standard"})
	require.NoError(t, err)
	require.Equal(t, 20, s.iterations)
	require.Equal(t, 3, s.warmups)
	require.Equal(t, time.Minute, s.duration)
	stats, err := summarizePerformance([]float64{1, 2, 3})
	require.NoError(t, err)
	require.InDelta(t, math.Sqrt(2.0/3), stats.StdDevMS, 1e-10)
	group := func(ms float64) map[string]*benchmarkGroup {
		return map[string]*benchmarkGroup{"docker": {Latency: map[string]*performanceStatistics{"exec/true": {P50MS: ms, Count: 100}}, Steps: map[int]*loadCounts{5: {}}}}
	}
	a, b := group(10), group(13)
	md, err := compareBenchmarks(a, b)
	require.NoError(t, err)
	require.Contains(t, md, "+30.0% | critical")
	b["docker"].Latency["exec/true"].Count--
	_, err = compareBenchmarks(a, b)
	require.ErrorContains(t, err, "unmatched measurement")
	b["docker"].Latency["exec/true"].Count++
	b["docker"].Steps[5].Dropped = 1
	_, err = compareBenchmarks(a, b)
	require.Error(t, err)
}
