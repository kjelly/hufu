package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// shardOf returns, per layer, the shard that selects each package/name pair,
// failing when a test is selected by no shard or by more than one.
func shardOf(t *testing.T, count int, weights map[string]float64, selected []suite) (short, integration map[string]int) {
	t.Helper()
	short, integration = map[string]int{}, map[string]int{}
	for index := range count {
		for _, entry := range (testShard{Index: index, Count: count, Weights: weights}).inventory(selected) {
			for layer, names := range map[*map[string]int][]string{&short: entry.Short, &integration: entry.Integration} {
				for _, name := range names {
					key := entry.Package + "/" + name
					if _, duplicate := (*layer)[key]; duplicate {
						t.Fatalf("shards=%d: %s selected more than once", count, key)
					}
					(*layer)[key] = index
				}
			}
		}
	}
	total := 0
	for _, entry := range selected {
		total += len(entry.Short) + len(entry.Integration)
	}
	if len(short)+len(integration) != total {
		t.Fatalf("shards=%d: selected %d of %d tests", count, len(short)+len(integration), total)
	}
	return short, integration
}

func loads(count int, weights map[string]float64, assigned map[string]int) []float64 {
	result := make([]float64, count)
	for key, index := range assigned {
		result[index] += weights[key]
	}
	return result
}

// Every package is spread evenly across the shards, because a shard runs its
// packages concurrently and is as slow as its slowest one. Shard totals only
// break ties, so they can differ while each package stays balanced.
func TestWeightedTestsAreBalancedPerPackageAndLayer(t *testing.T) {
	selected := []suite{
		{Package: "example/a", Short: []string{"TestHuge", "TestLarge", "TestMedium", "TestSmall", "TestUnmeasured"}, Integration: []string{"TestProcess", "TestDatabase"}},
		{Package: "example/b", Short: []string{"TestLarge", "TestTiny"}, Integration: []string{"TestProcess", "TestReplay"}},
	}
	weights := map[string]float64{
		"example/a/TestHuge": 100, "example/a/TestLarge": 60, "example/b/TestLarge": 60, "example/a/TestMedium": 30,
		"example/a/TestSmall": 10, "example/b/TestTiny": 10,
		"example/a/TestProcess": 50, "example/b/TestProcess": 40, "example/a/TestDatabase": 30, "example/b/TestReplay": 20,
		"example/absent/TestRemoved": 500,
	}
	for _, tc := range []struct {
		count             int
		short             map[string]int
		shortLoads        []float64
		integrationLoads  []float64
		integrationShards map[string]int
	}{
		{
			count: 2,
			short: map[string]int{
				"example/a/TestHuge": 0, "example/a/TestLarge": 1, "example/b/TestLarge": 0, "example/a/TestMedium": 1,
				"example/a/TestSmall": 1, "example/b/TestTiny": 1,
			},
			shortLoads:        []float64{160, 110},
			integrationLoads:  []float64{70, 70},
			integrationShards: map[string]int{"example/a/TestProcess": 0, "example/b/TestProcess": 1, "example/a/TestDatabase": 1, "example/b/TestReplay": 0},
		},
		{
			count: 3,
			short: map[string]int{
				"example/a/TestHuge": 0, "example/a/TestLarge": 1, "example/b/TestLarge": 2, "example/a/TestMedium": 2,
				"example/a/TestSmall": 2, "example/b/TestTiny": 1,
			},
			shortLoads:        []float64{100, 70, 100},
			integrationLoads:  []float64{50, 50, 40},
			integrationShards: map[string]int{"example/a/TestProcess": 0, "example/b/TestProcess": 2, "example/a/TestDatabase": 1, "example/b/TestReplay": 1},
		},
	} {
		t.Run(fmt.Sprintf("shards=%d", tc.count), func(t *testing.T) {
			short, integration := shardOf(t, tc.count, weights, selected)
			for key, want := range tc.short {
				if short[key] != want {
					t.Errorf("short %s on shard %d, want %d", key, short[key], want)
				}
			}
			if !reflect.DeepEqual(integration, tc.integrationShards) {
				t.Errorf("integration shards = %v, want %v", integration, tc.integrationShards)
			}
			if got := loads(tc.count, weights, short); !slices.Equal(got, tc.shortLoads) {
				t.Errorf("short loads = %v, want %v", got, tc.shortLoads)
			}
			if got := loads(tc.count, weights, integration); !slices.Equal(got, tc.integrationLoads) {
				t.Errorf("integration loads = %v, want %v", got, tc.integrationLoads)
			}
			// A test without a recorded weight keeps its hashed shard.
			hashed := testShard{Index: short["example/a/TestUnmeasured"], Count: tc.count}
			if !hashed.contains("example/a", "TestUnmeasured") {
				t.Error("unmeasured test left its hashed shard")
			}
		})
	}
}

func TestWeightedAssignmentIgnoresOrderAndUnmeasuredAdditions(t *testing.T) {
	weights := map[string]float64{"example/a/TestOne": 9, "example/a/TestTwo": 7, "example/a/TestThree": 7, "example/b/TestFour": 5, "example/b/TestFive": 4}
	base := []suite{
		{Package: "example/a", Short: []string{"TestOne", "TestTwo", "TestThree", "TestPlain"}},
		{Package: "example/b", Short: []string{"TestFour"}, Integration: []string{"TestFive"}},
	}
	for _, tc := range []struct {
		name     string
		selected []suite
	}{
		{"same inventory again", base},
		{"reordered packages and tests", []suite{
			{Package: "example/b", Short: []string{"TestFour"}, Integration: []string{"TestFive"}},
			{Package: "example/a", Short: []string{"TestPlain", "TestThree", "TestTwo", "TestOne"}},
		}},
		{"unmeasured tests and packages added", []suite{
			{Package: "example/a", Short: []string{"TestNew", "TestOne", "TestTwo", "TestThree", "TestPlain"}, Integration: []string{"TestNewProcess"}},
			{Package: "example/b", Short: []string{"TestFour"}, Integration: []string{"TestFive"}},
			{Package: "example/c", Short: []string{"TestOther"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, count := range []int{2, 3, 6} {
				wantShort, wantIntegration := shardOf(t, count, weights, base)
				gotShort, gotIntegration := shardOf(t, count, weights, tc.selected)
				for key, want := range wantShort {
					if gotShort[key] != want {
						t.Errorf("shards=%d: short %s moved from %d to %d", count, key, want, gotShort[key])
					}
				}
				for key, want := range wantIntegration {
					if gotIntegration[key] != want {
						t.Errorf("shards=%d: integration %s moved from %d to %d", count, key, want, gotIntegration[key])
					}
				}
			}
		})
	}
}

func TestExcludedTestsLeaveTheInventoryBeforeSharding(t *testing.T) {
	selected := []suite{
		{Package: "example/a", Short: []string{"TestDedicated", "TestLarge", "TestSmall"}, Integration: []string{"TestProcess"}},
		{Package: "example/b", Short: []string{"TestLarge"}, Integration: []string{"TestDedicated"}},
	}
	weights := map[string]float64{"example/a/TestDedicated": 100, "example/a/TestLarge": 10, "example/b/TestLarge": 10, "example/a/TestSmall": 1}
	for _, tc := range []struct {
		name     string
		excluded []string
		want     []suite
		loads    []float64
	}{
		{name: "none", want: selected, loads: []float64{100, 21}},
		{name: "unknown name", excluded: []string{"TestAbsent"}, want: selected, loads: []float64{100, 21}},
		{
			name: "dedicated test", excluded: []string{"TestDedicated"},
			want: []suite{
				{Package: "example/a", Short: []string{"TestLarge", "TestSmall"}, Integration: []string{"TestProcess"}},
				{Package: "example/b", Short: []string{"TestLarge"}, Integration: []string{}},
			},
			loads: []float64{10, 11},
		},
		{
			name: "several names", excluded: []string{"TestDedicated", "TestProcess"},
			want: []suite{
				{Package: "example/a", Short: []string{"TestLarge", "TestSmall"}, Integration: []string{}},
				{Package: "example/b", Short: []string{"TestLarge"}, Integration: []string{}},
			},
			loads: []float64{10, 11},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := fmt.Sprint(selected)
			got := excludeTests(selected, tc.excluded)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("inventory = %v, want %v", got, tc.want)
			}
			if fmt.Sprint(selected) != before {
				t.Fatal("exclusion mutated the discovered inventory")
			}
			// The excluded duration no longer occupies a shard.
			short, _ := shardOf(t, 2, weights, got)
			if loads := loads(2, weights, short); !slices.Equal(loads, tc.loads) {
				t.Fatalf("short loads = %v, want %v", loads, tc.loads)
			}
		})
	}
}

func TestParseWeightsRejectsMalformedFiles(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		valid      bool
	}{
		{"empty object", `{}`, true},
		{"measured tests", `{"example/a/TestOne": 3.5, "example/a/b/TestTwo": 120}`, true},
		{"not json", `{`, false},
		{"array", `[]`, false},
		{"missing package", `{"TestOne": 3}`, false},
		{"not a test", `{"example/a/BenchmarkOne": 3}`, false},
		{"zero", `{"example/a/TestOne": 0}`, false},
		{"negative", `{"example/a/TestOne": -1}`, false},
		{"string value", `{"example/a/TestOne": "3"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseWeights([]byte(tc.data)); (err == nil) != tc.valid {
				t.Fatalf("parseWeights error = %v, valid = %v", err, tc.valid)
			}
		})
	}
}

func TestRecordedWeightsAreGenerated(t *testing.T) {
	for _, tc := range []struct {
		layer, cgo, file string
	}{
		{"full", "0", "weights-cgo-free.json"},
		{"full", "1", "weights.json"},
		{"short", "0", "weights.json"},
		{"integration", "0", "weights.json"},
	} {
		t.Run(tc.layer+"/cgo="+tc.cgo, func(t *testing.T) {
			t.Setenv("CGO_ENABLED", tc.cgo)
			data, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			checkGeneratedWeights(t, weightsForLayer(tc.layer), data)
		})
	}
}

func checkGeneratedWeights(t *testing.T, weights map[string]float64, data []byte) {
	t.Helper()
	if len(weights) == 0 {
		t.Fatal("empty weights")
	}
	for key, seconds := range weights {
		if seconds < minimumWeightSeconds {
			t.Errorf("%s: %.1fs is below the %ds recording threshold", key, seconds, minimumWeightSeconds)
		}
		if !strings.HasPrefix(key, "github.com/kjelly/hufu/") {
			t.Errorf("%s is not a test of this module", key)
		}
	}
	// The file is generated: its bytes must be what -write-weights produces.
	output := filepath.Join(t.TempDir(), "weights.json")
	run := filepath.Join(t.TempDir(), "run", "short-a")
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	var events strings.Builder
	for key, seconds := range weights {
		separator := strings.LastIndex(key, "/")
		fmt.Fprintf(&events, `{"Action":"pass","Package":%q,"Test":%q,"Elapsed":%v}`+"\n", key[:separator], key[separator+1:], seconds)
	}
	if err := os.WriteFile(filepath.Join(run, "tests.jsonl"), []byte(events.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeWeights(output, []string{filepath.Dir(run)}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Fatal("selected weights differ from the expected generated file")
	}
}

func TestMeasureWeightsPredictsWallTimeContribution(t *testing.T) {
	root := t.TempDir()
	write := func(run, job, contents string) {
		t.Helper()
		dir := filepath.Join(root, run, job)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tests.jsonl"), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	event := func(action, pkg, test string, elapsed float64) string {
		return fmt.Sprintf(`{"Action":%q,"Package":%q,"Test":%q,"Elapsed":%v}`+"\n", action, pkg, test, elapsed)
	}
	const a, b = "example/a/Tests", "example/b"
	write("run-1", "short-a", strings.Join([]string{
		// Sequential: the elapsed time already contains the sequential child.
		event("pass", a, "TestSlow", 10), event("pass", a, "TestSlow/child", 9),
		event("pass", a, "TestSplit", 4),
		event("pass", a, "TestLight", 0.92),
		// Parallel: its elapsed time overlaps with other parallel tests.
		event("pause", a, "TestParallel", 0), event("cont", a, "TestParallel", 0), event("pass", a, "TestParallel", 30),
		// A sequential parent's elapsed time excludes its parallel subtests.
		event("pass", a, "TestParent", 2), event("pass", a, "TestParent/sequential", 1),
		event("pause", a, "TestParent/first", 0), event("pass", a, "TestParent/first", 6),
		event("pause", a, "TestParent/second", 0), event("pass", a, "TestParent/second", 9),
		event("pause", a, "TestParallelParent", 0), event("pass", a, "TestParallelParent", 3),
		event("pause", a, "TestParallelParent/child", 0), event("pass", a, "TestParallelParent/child", 12),
		event("pause", a, "TestParallelParent/child/nested", 0), event("pass", a, "TestParallelParent/child/nested", 3),
		// Only passing top-level tests are measured.
		event("fail", a, "TestFailed", 50), event("pause", a, "TestFailed/child", 0), event("pass", a, "TestFailed/child", 60),
		event("skip", a, "TestSkipped", 50),
		event("pass", a, "", 70),
		"not a json line\n",
	}, ""))
	write("run-1", "short-b", event("pass", a, "TestSplit", 5)+event("pass", b, "TestOnce", 1.04))
	write("run-2", "integration-0", strings.Join([]string{
		event("pass", a, "TestSlow", 20), event("pass", a, "TestSplit", 3), event("pass", a, "TestLight", 1),
		event("pause", a, "TestParallel", 0), event("pass", a, "TestParallel", 60),
	}, ""))
	got, err := measureWeights([]string{filepath.Join(root, "run-1"), filepath.Join(root, "run-2")})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{
		a + "/TestSlow":           15, // mean of 10 and 20
		a + "/TestSplit":          6,  // mean of 4+5 and 3
		a + "/TestLight":          1,  // 0.96 rounds to the threshold
		a + "/TestParallel":       (30 + 60) / 2.0 / parallelSpeedup,
		a + "/TestParent":         2 + (6+9)/parallelSpeedup, // averaged over the one run that executed it
		a + "/TestParallelParent": (3 + 12 + 3) / parallelSpeedup,
		b + "/TestOnce":           1,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("weights = %v, want %v", got, want)
	}
	for _, dirs := range [][]string{nil, {filepath.Join(root, "missing")}, {t.TempDir()}} {
		if _, err := measureWeights(dirs); err == nil {
			t.Fatalf("measureWeights(%v) accepted a run without results", dirs)
		}
	}
}
