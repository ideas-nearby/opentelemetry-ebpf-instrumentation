// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSnapshotRoundTrip(t *testing.T) {
	snap := Snapshot{
		Version:     snapshotVersion,
		Kind:        snapshotKindDaily,
		GeneratedAt: "2026-05-05T06:00:00Z",
		PeriodStart: "2026-05-01",
		PeriodEnd:   "2026-05-05",
		Runs: []RunMeta{
			{RunID: "1", CreatedAt: "2026-05-01T00:00:00Z", Workflow: "wf-A", Conclusion: "success"},
		},
		Results: []TestResult{
			{RunID: "1", Workflow: "wf-A", Package: "pkg/x", Test: "TestX", Outcome: "passed"},
		},
	}

	path := filepath.Join(t.TempDir(), "snapshot.json")
	require.NoError(t, writeSnapshot(path, snap))

	got, err := readSnapshot(path)
	require.NoError(t, err)
	require.Equal(t, snap, got)
}

func TestMergeSnapshotsDeduplicates(t *testing.T) {
	// Two snapshots with overlapping runs and results.
	// Dedup keys: run_id for runs, (run_id, package, test) for results.
	// Run 2 appears in both snapshots and must collapse to one.
	snapA := Snapshot{
		Runs: []RunMeta{
			{RunID: "1", CreatedAt: "2026-05-01T00:00:00Z", Workflow: "wf"},
			{RunID: "2", CreatedAt: "2026-05-02T00:00:00Z", Workflow: "wf"},
		},
		Results: []TestResult{
			{RunID: "1", Workflow: "wf", Package: "pkg", Test: "TestX", Outcome: "passed"},
			{RunID: "2", Workflow: "wf", Package: "pkg", Test: "TestX", Outcome: "failed"},
		},
	}
	snapB := Snapshot{
		Runs: []RunMeta{
			{RunID: "2", CreatedAt: "2026-05-02T00:00:00Z", Workflow: "wf"}, // duplicate
			{RunID: "3", CreatedAt: "2026-05-03T00:00:00Z", Workflow: "wf"},
		},
		Results: []TestResult{
			{RunID: "2", Workflow: "wf", Package: "pkg", Test: "TestX", Outcome: "failed"}, // duplicate
			{RunID: "3", Workflow: "wf", Package: "pkg", Test: "TestX", Outcome: "passed"},
		},
	}

	runs, results := mergeSnapshots([]Snapshot{snapA, snapB})
	require.Len(t, runs, 3)
	require.Len(t, results, 3)

	// Same test name in a different package must not merge.
	snapC := Snapshot{
		Results: []TestResult{
			{RunID: "1", Workflow: "wf", Package: "pkg/other", Test: "TestX", Outcome: "passed"},
		},
	}
	_, results = mergeSnapshots([]Snapshot{snapA, snapC})
	require.Len(t, results, 3) // pkg/TestX (run 1), pkg/TestX (run 2), pkg/other/TestX (run 1)
}

func TestFilterByDate(t *testing.T) {
	runs := []RunMeta{
		{RunID: "old", CreatedAt: "2026-04-20T00:00:00Z"},
		{RunID: "new", CreatedAt: "2026-05-04T00:00:00Z"},
	}
	results := []TestResult{
		{RunID: "old", Test: "TestX"},
		{RunID: "new", Test: "TestX"},
	}

	gotRuns, gotResults := filterByDate(runs, results, "2026-05-01")
	require.Len(t, gotRuns, 1)
	require.Equal(t, "new", gotRuns[0].RunID)
	require.Len(t, gotResults, 1)
	require.Equal(t, "new", gotResults[0].RunID)
}

func TestLoadSnapshotsRecursive(t *testing.T) {
	dir := t.TempDir()
	snap1 := Snapshot{Version: snapshotVersion, Kind: snapshotKindDaily, Runs: []RunMeta{{RunID: "1"}}}
	snap2 := Snapshot{Version: snapshotVersion, Kind: snapshotKindDaily, Runs: []RunMeta{{RunID: "2"}}}
	require.NoError(t, writeSnapshot(filepath.Join(dir, "run-1", "snapshot.json"), snap1))
	require.NoError(t, writeSnapshot(filepath.Join(dir, "run-2", "snapshot.json"), snap2))

	snaps, err := loadSnapshots(dir)
	require.NoError(t, err)
	require.Len(t, snaps, 2)
}

func TestValidateSince(t *testing.T) {
	t.Run("date-only", func(t *testing.T) {
		require.NoError(t, validateSince("2026-05-18"))
	})
	t.Run("rfc3339", func(t *testing.T) {
		require.NoError(t, validateSince("2026-05-18T06:00:00Z"))
	})
	t.Run("garbage", func(t *testing.T) {
		err := validateSince("last-monday")
		require.Error(t, err)
		require.Contains(t, err.Error(), "YYYY-MM-DD or RFC3339")
	})
	t.Run("nearly-valid", func(t *testing.T) {
		require.Error(t, validateSince("2026/05/18"))
	})
}

func TestReadSnapshotRejectsFutureVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"version": 999, "kind": "daily"}`), 0o644))

	_, err := readSnapshot(path)
	require.Error(t, err)
	require.Contains(t, err.Error(), "newer than supported")
}

func TestMergeSnapshotsPreservesWorstOutcomeAcrossShards(t *testing.T) {
	outcomes := []string{"unknown", "skipped", "passed", "flaky-passed", "failed"}
	for i, first := range outcomes {
		for j, second := range outcomes {
			t.Run(first+"/"+second, func(t *testing.T) {
				results := []TestResult{
					{RunID: "1", Workflow: "wf", Package: "pkg", Test: "TestX", Outcome: first},
					{RunID: "1", Workflow: "wf", Package: "pkg", Test: "TestX", Outcome: second},
				}
				for k := range results {
					if results[k].Outcome == "failed" || results[k].Outcome == "flaky-passed" {
						results[k].ErrorFingerprint = "timeout"
						results[k].ErrorSnippet = "context deadline exceeded"
					}
				}
				want := results[0]
				if j > i {
					want = results[1]
				}
				for _, snaps := range [][]Snapshot{
					{{Results: results}},
					{{Results: results[:1]}, {Results: results[1:]}},
				} {
					_, got := mergeSnapshots(snaps)
					require.Equal(t, []TestResult{want}, got)
				}
			})
		}
	}
}

func TestMergeSnapshotsPrefersErrorDetails(t *testing.T) {
	tests := []struct {
		name   string
		first  TestResult
		second TestResult
		want   TestResult
	}{
		{
			name:   "missing details",
			second: TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
			want:   TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
		},
		{
			name:   "missing fingerprint",
			first:  TestResult{ErrorSnippet: "no error output"},
			second: TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
			want:   TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
		},
		{
			name:   "missing snippet",
			first:  TestResult{ErrorFingerprint: "timeout"},
			second: TestResult{ErrorFingerprint: "panic", ErrorSnippet: "panic: bad value"},
			want:   TestResult{ErrorFingerprint: "panic", ErrorSnippet: "panic: bad value"},
		},
		{
			name:   "snippet alone",
			second: TestResult{ErrorSnippet: "panic: bad value"},
			want:   TestResult{ErrorSnippet: "panic: bad value"},
		},
		{
			name:   "fingerprint alone",
			second: TestResult{ErrorFingerprint: "timeout"},
			want:   TestResult{ErrorFingerprint: "timeout"},
		},
		{
			name:   "severity before details",
			first:  TestResult{Outcome: "failed"},
			second: TestResult{Outcome: "flaky-passed", ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
			want:   TestResult{Outcome: "failed"},
		},
		{
			name:   "replace entire lower ranked result",
			first:  TestResult{Outcome: "flaky-passed", ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
			second: TestResult{Outcome: "failed"},
			want:   TestResult{Outcome: "failed"},
		},
		{
			name:  "keep populated details",
			first: TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
			want:  TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
		},
		{
			name:   "keep first complete result",
			first:  TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
			second: TestResult{ErrorFingerprint: "panic", ErrorSnippet: "panic: bad value"},
			want:   TestResult{ErrorFingerprint: "timeout", ErrorSnippet: "context deadline exceeded"},
		},
		{
			name:   "prefer fingerprint over snippet",
			first:  TestResult{ErrorSnippet: "context deadline exceeded"},
			second: TestResult{ErrorFingerprint: "panic"},
			want:   TestResult{ErrorFingerprint: "panic"},
		},
		{
			name:   "do not discard fingerprint for snippet",
			first:  TestResult{ErrorFingerprint: "timeout"},
			second: TestResult{ErrorSnippet: "panic: bad value"},
			want:   TestResult{ErrorFingerprint: "timeout"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, result := range []*TestResult{&tt.first, &tt.second, &tt.want} {
				result.RunID = "1"
				result.Package = "pkg"
				result.Test = "TestX"
				if result.Outcome == "" {
					result.Outcome = "failed"
				}
			}
			_, got := mergeSnapshots([]Snapshot{{Results: []TestResult{tt.first}}, {Results: []TestResult{tt.second}}})
			require.Equal(t, []TestResult{tt.want}, got)
		})
	}
}

func TestMergeSnapshotsPreservesShardFailuresInReport(t *testing.T) {
	for _, outcome := range []string{"failed", "flaky-passed"} {
		t.Run(outcome, func(t *testing.T) {
			meta := RunMeta{RunID: "1", Workflow: "Unit tests", CreatedAt: "2026-05-01T00:00:00Z"}
			metaMap := map[string]RunMeta{"1": meta}
			dir := t.TempDir()
			for _, arch := range []string{"amd64", "arm64"} {
				event := TestEvent{Package: "pkg", Test: "TestX", Action: "pass"}
				events := []TestEvent{event}
				if arch == "arm64" {
					event.Action = "output"
					event.Output = "panic: shard failed\n"
					events = []TestEvent{event}
					event.Action = "fail"
					event.Output = ""
					events = append(events, event)
					if outcome == "flaky-passed" {
						event.Action = "pass"
						events = append(events, event)
					}
				}
				var log bytes.Buffer
				for _, event := range events {
					require.NoError(t, json.NewEncoder(&log).Encode(event))
				}
				path := filepath.Join(dir, "1", "unit-reports-0-"+arch+"-1")
				require.NoError(t, os.MkdirAll(path, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(path, "tests.log"), log.Bytes(), 0o644))
			}
			results, err := parseAllReports(dir, "", metaMap)
			require.NoError(t, err)
			require.Len(t, results, 2)
			require.Equal(t, "passed", results[0].Outcome)
			require.Equal(t, outcome, results[1].Outcome)
			require.NotEmpty(t, results[1].ErrorFingerprint)
			require.NotEmpty(t, results[1].ErrorSnippet)
			var daily bytes.Buffer
			require.NoError(t, writeReport(&daily, "Report", results, metaMap, "test/repo"))

			snap := Snapshot{Version: snapshotVersion, Kind: snapshotKindDaily, Runs: []RunMeta{meta}, Results: results}
			path := filepath.Join(t.TempDir(), "snapshot.json")
			for range 2 {
				require.NoError(t, writeSnapshot(path, snap))
				loaded, err := readSnapshot(path)
				require.NoError(t, err)
				runs, merged := mergeSnapshots([]Snapshot{loaded, loaded})
				require.Equal(t, []RunMeta{meta}, runs)
				require.Equal(t, []TestResult{results[1]}, merged)
				var weekly bytes.Buffer
				require.NoError(t, writeReport(&weekly, "Report", merged, metaMap, "test/repo"))
				require.Equal(t, daily.String(), weekly.String())
				snap = Snapshot{Version: snapshotVersion, Kind: snapshotKindWeekly, Runs: runs, Results: merged}
			}
		})
	}
}
