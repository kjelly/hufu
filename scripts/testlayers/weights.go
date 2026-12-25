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

// weights.json records the measured duration, in seconds, of every top-level
// test slow enough to unbalance a shard. Regenerate it with -write-weights.
//
//go:embed weights.json
var embeddedWeights []byte

// minimumWeightSeconds keeps the recorded set small. Faster tests are spread
// by hash, which balances them well enough in aggregate.
const minimumWeightSeconds = 3

var recordedWeights = mustParseWeights(embeddedWeights)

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

// balance assigns every candidate that has a recorded weight to a shard:
// heaviest first, each onto the shard that is lightest so far. Ties resolve by
// key and by the lowest shard index, so the result depends only on the weights
// and on which weighted tests are present, never on discovery order or on
// tests without a weight.
func balance(count int, weights map[string]float64, candidates []string) map[string]int {
	weighted := make([]string, 0, len(candidates))
	for _, key := range candidates {
		if weights[key] > 0 {
			weighted = append(weighted, key)
		}
	}
	slices.SortFunc(weighted, func(a, b string) int {
		if weights[a] != weights[b] {
			if weights[a] > weights[b] {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	weighted = slices.Compact(weighted)
	loads := make([]float64, count)
	assigned := make(map[string]int, len(weighted))
	for _, key := range weighted {
		lightest := 0
		for index := range loads {
			if loads[index] < loads[lightest] {
				lightest = index
			}
		}
		assigned[key] = lightest
		loads[lightest] += weights[key]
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

// measureRun sums the elapsed seconds of each passing top-level test across
// every tests.jsonl below one CI run directory. A test split over several
// jobs, each reporting its own pass, therefore counts with its total.
func measureRun(dir string) (map[string]float64, error) {
	totals := map[string]float64{}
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
			if json.Unmarshal(scanner.Bytes(), &event) != nil {
				continue
			}
			if event.Action == "pass" && event.Package != "" && event.Test != "" && !strings.Contains(event.Test, "/") {
				totals[event.Package+"/"+event.Test] += event.Elapsed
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
