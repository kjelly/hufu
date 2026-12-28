package main

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// weights.json records, for every top-level test slow enough to unbalance a
// shard, the seconds it is predicted to add to its package's wall time.
// Regenerate it with -write-weights.
//
//go:embed weights.json
var embeddedWeights []byte

// minimumWeightSeconds keeps the recorded set small. Lighter tests are spread
// by hash, which balances them well enough in aggregate.
const minimumWeightSeconds = 1

// parallelSpeedup converts the summed elapsed time of parallel tests into
// package wall time. Parallel tests overlap, so their elapsed times add up to
// more than the wall time they occupy; a sequential test occupies its elapsed
// time in full. The value is fitted to CI race runs on four-CPU runners with
// -parallel 4 (docs/reference/test-layers.md).
const parallelSpeedup = 3.0

var recordedWeights = mustParseWeights(embeddedWeights)

// The full CGO-free suite has a different cost distribution from the race
// jobs. See docs/reference/test-layers.md for the measurements.
//
//go:embed weights-cgo-free.json
var embeddedCGOFreeWeights []byte

var cgoFreeWeights = mustParseWeights(embeddedCGOFreeWeights)

func weightsForLayer(layer string) map[string]float64 {
	if layer == "full" && os.Getenv("CGO_ENABLED") == "0" {
		return cgoFreeWeights
	}
	return recordedWeights
}

func mustParseWeights(data []byte) map[string]float64 {
	weights, err := parseWeights(data)
	if err != nil {
		panic(fmt.Sprintf("embedded weights.json: %v", err))
	}
	return weights
}

func parseWeights(data []byte) (map[string]float64, error) {
	var weights map[string]float64
	if err := json.Unmarshal(data, &weights); err != nil {
		return nil, fmt.Errorf("parsing test weights: %w", err)
	}
	for key, seconds := range weights {
		separator := strings.LastIndex(key, "/")
		if separator <= 0 || !strings.HasPrefix(key[separator+1:], "Test") {
			return nil, fmt.Errorf("test weight key %q must be <package>/<Test>", key)
		}
		if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
			return nil, fmt.Errorf("test weight for %q must be a positive number of seconds", key)
		}
	}
	return weights, nil
}

// balance assigns every candidate that has a recorded weight to a shard.
// Packages are taken heaviest first and, within a package, tests heaviest
// first. Each test goes to the shard that so far holds the least of that
// package, then the least in total, then the lowest index. go test runs
// packages concurrently, so a shard is as slow as its slowest package: every
// package is spread evenly rather than only the shard totals. The result
// depends only on the weights and on which weighted tests are present, never
// on discovery order or on tests without a weight.
func balance(count int, weights map[string]float64, candidates []string) map[string]int {
	packages := map[string][]string{}
	totals := map[string]float64{}
	for _, key := range candidates {
		if weights[key] > 0 {
			pkg := key[:strings.LastIndex(key, "/")]
			packages[pkg] = append(packages[pkg], key)
			totals[pkg] += weights[key]
		}
	}
	order := make([]string, 0, len(packages))
	for pkg := range packages {
		order = append(order, pkg)
	}
	heaviestFirst := func(weight map[string]float64) func(a, b string) int {
		return func(a, b string) int {
			if weight[a] != weight[b] {
				if weight[a] > weight[b] {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		}
	}
	slices.SortFunc(order, heaviestFirst(totals))
	shardLoads := make([]float64, count)
	assigned := map[string]int{}
	for _, pkg := range order {
		keys := packages[pkg]
		slices.SortFunc(keys, heaviestFirst(weights))
		packageLoads := make([]float64, count)
		for _, key := range slices.Compact(keys) {
			lightest := 0
			for index := range count {
				if packageLoads[index] < packageLoads[lightest] ||
					packageLoads[index] == packageLoads[lightest] && shardLoads[index] < shardLoads[lightest] {
					lightest = index
				}
			}
			assigned[key] = lightest
			packageLoads[lightest] += weights[key]
			shardLoads[lightest] += weights[key]
		}
	}
	return assigned
}

// excludeTests removes the named top-level tests from every package before
// sharding, so a test that another job owns does not occupy a shard here.
func excludeTests(selected []suite, names []string) []suite {
	if len(names) == 0 {
		return selected
	}
	keep := func(name string) bool { return slices.Contains(names, name) }
	filtered := make([]suite, 0, len(selected))
	for _, entry := range selected {
		filtered = append(filtered, suite{
			Package:     entry.Package,
			Short:       slices.DeleteFunc(slices.Clone(entry.Short), keep),
			Integration: slices.DeleteFunc(slices.Clone(entry.Integration), keep),
		})
	}
	return filtered
}

type testEvent struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
}

// measureRun predicts, for each passing top-level test below one CI run
// directory, the seconds it adds to its package's wall time. A test that does
// not call t.Parallel counts with its elapsed time, which already contains its
// sequential subtests. test2json reports a "pause" event for every test or
// subtest that calls t.Parallel; a parent's elapsed time excludes such
// subtests, so each parallel test and subtest adds its own elapsed time
// divided by parallelSpeedup. A test split over several jobs, each reporting
// its own pass, counts with its total.
func measureRun(dir string) (map[string]float64, error) {
	type testID struct{ pkg, name string }
	elapsed := map[testID]float64{}
	parallel := map[testID]bool{}
	files := 0
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() != "tests.jsonl" {
			return nil
		}
		files++
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
		for scanner.Scan() {
			var event testEvent
			// go test -json output can be interleaved with plain build
			// diagnostics; only well-formed events carry a measurement.
			if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Package == "" || event.Test == "" {
				continue
			}
			id := testID{event.Package, event.Test}
			switch event.Action {
			case "pause":
				parallel[id] = true
			case "pass":
				elapsed[id] += event.Elapsed
			}
		}
		return scanner.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("reading test results below %s: %w", dir, err)
	}
	if files == 0 {
		return nil, fmt.Errorf("no tests.jsonl below %s", dir)
	}
	totals := map[string]float64{}
	passed := map[string]bool{}
	for id, seconds := range elapsed {
		top, _, nested := strings.Cut(id.name, "/")
		topKey := id.pkg + "/" + top
		if !nested {
			passed[topKey] = true
		}
		switch {
		case parallel[id]:
			totals[topKey] += seconds / parallelSpeedup
		case !nested:
			totals[topKey] += seconds
		}
	}
	// A subtest can pass under a top-level test that did not.
	for key := range totals {
		if !passed[key] {
			delete(totals, key)
		}
	}
	return totals, nil
}

// measureWeights averages each test over the runs that executed it and keeps
// those at or above minimumWeightSeconds, rounded to a tenth of a second.
func measureWeights(runDirs []string) (map[string]float64, error) {
	if len(runDirs) == 0 {
		return nil, fmt.Errorf("at least one CI run directory is required")
	}
	sums, runs := map[string]float64{}, map[string]int{}
	for _, dir := range runDirs {
		totals, err := measureRun(dir)
		if err != nil {
			return nil, err
		}
		for key, seconds := range totals {
			sums[key] += seconds
			runs[key]++
		}
	}
	weights := map[string]float64{}
	for key, sum := range sums {
		if mean := math.Round(sum/float64(runs[key])*10) / 10; mean >= minimumWeightSeconds {
			weights[key] = mean
		}
	}
	return weights, nil
}

func writeWeights(output string, runDirs []string) error {
	weights, err := measureWeights(runDirs)
	if err != nil {
		return err
	}
	// encoding/json writes map keys in sorted order, keeping diffs reviewable.
	data, err := json.MarshalIndent(weights, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding test weights: %w", err)
	}
	if err := os.WriteFile(output, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("writing test weights: %w", err)
	}
	return nil
}
