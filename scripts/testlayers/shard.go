package main

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strings"
)

type testShard struct {
	Index int
	Count int
}

func (shard testShard) validate() error {
	if shard.Count < 1 || shard.Index < 0 || shard.Index >= shard.Count {
		return fmt.Errorf("shard index %d must be in [0, %d), with a positive shard count", shard.Index, shard.Count)
	}
	return nil
}

// Assign each package/name pair once, independently of discovery order or
// unrelated test additions. The exceptions below are fixed for reproducible local runs.
func (shard testShard) contains(pkg, name string) bool {
	// In run 49464785590 the three slowest ordinary team tests all hash
	// to shard 2 at count 4. Leave FindingReview there and move the next
	// two to the lightest remaining shards (docs/reference/test-layers.md).
	// Run 51645062836 timed out shard 2 twice, so its next two slowest serial
	// tests move to shards 0 and 1.
	if shard.Count == 4 && pkg == "github.com/kjelly/hufu/internal/team" {
		switch name {
		case "TestHufuPRReviewerDescribesMaskedGoAssignment":
			return shard.Index == 0
		case "TestPinnedCandidateMappingValueLimit", "TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay":
			return shard.Index == 1
		case "TestHufuPRLegacyRuntimeCollection":
			return shard.Index == 3
		}
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(pkg + "/" + name))
	return hash.Sum64()%uint64(shard.Count) == uint64(shard.Index)
}

func (shard testShard) inventory(selected []suite) []suite {
	if shard.Count == 1 {
		return selected
	}
	filtered := make([]suite, 0, len(selected))
	for _, entry := range selected {
		pick := func(names []string) []string {
			var chosen []string
			for _, name := range names {
				if shard.contains(entry.Package, name) {
					chosen = append(chosen, name)
				}
			}
			return chosen
		}
		filtered = append(filtered, suite{Package: entry.Package, Short: pick(entry.Short), Integration: pick(entry.Integration)})
	}
	return filtered
}

func (shard testShard) commands(layer string, selected []suite, extra []string) ([][]string, error) {
	if err := shard.validate(); err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"short", "integration", "full"}, layer) {
		return nil, fmt.Errorf("invalid layer %q", layer)
	}
	if shard.Count == 1 {
		return testCommands(layer, selected, extra)
	}
	if layer == "integration" && !slices.ContainsFunc(selected, func(entry suite) bool { return len(entry.Integration) > 0 }) {
		return nil, fmt.Errorf("no integration tests selected")
	}
	base := append([]string{"test", "-p", "2", "-count=1", "-timeout", "20m"}, extra...)
	if layer == "short" {
		base = append(base, "-short")
	}
	names := make(map[string][]string, len(selected))
	for _, entry := range shard.inventory(selected) {
		switch layer {
		case "short":
			names[entry.Package] = entry.Short
		case "integration":
			names[entry.Package] = entry.Integration
		case "full":
			names[entry.Package] = append(slices.Clone(entry.Short), entry.Integration...)
		default:
			return nil, fmt.Errorf("invalid layer %q", layer)
		}
	}
	// Unfiltered short/full runs also execute examples and fuzz seeds. Keep
	// those on shard zero, including packages with no assigned Test function.
	auxiliary := shard.Index == 0 && layer != "integration"
	return matchingTestCommands(base, selected, names, auxiliary), nil
}

// maxRunPatternBytes keeps every -run argument well below Linux's
// MAX_ARG_STRLEN (32 pages, 128 KiB per argument). A sharded full-layer
// internal/team filter alone exceeds that limit, and exec then fails with
// "argument list too long" before any test runs.
const maxRunPatternBytes = 96 << 10

// Combine package invocations only when the union filter cannot select a test
// assigned to another layer or shard in any participating package and fits in
// one -run argument. Otherwise run each package separately, splitting an
// oversized package filter into consecutive invocations so every selected
// test (and, on the auxiliary shard, each package's examples and fuzz seeds)
// still runs exactly once.
func matchingTestCommands(base []string, selected []suite, names map[string][]string, auxiliary bool) [][]string {
	var active []suite
	var union []string
	for _, entry := range selected {
		if len(names[entry.Package]) > 0 || auxiliary {
			active = append(active, entry)
			union = append(union, names[entry.Package]...)
		}
	}
	if len(active) == 0 {
		return nil
	}
	slices.Sort(union)
	union = slices.Compact(union)
	collision := false
	for _, entry := range active {
		for _, name := range append(slices.Clone(entry.Short), entry.Integration...) {
			_, inUnion := slices.BinarySearch(union, name)
			if inUnion && !slices.Contains(names[entry.Package], name) {
				collision = true
			}
		}
	}
	if combined := runPattern(union, auxiliary); !collision && len(combined) <= maxRunPatternBytes {
		command := append(slices.Clone(base), "-run", combined)
		for _, entry := range active {
			command = append(command, entry.Package)
		}
		return [][]string{command}
	}
	var commands [][]string
	for _, entry := range active {
		for index, chunk := range runPatternChunks(names[entry.Package], auxiliary) {
			commands = append(commands, append(slices.Clone(base), "-run", runPattern(chunk, auxiliary && index == 0), entry.Package))
		}
	}
	return commands
}

const auxiliaryRunPattern = "Example.*|Fuzz.*"

func runPattern(chosen []string, auxiliary bool) string {
	result := exactPattern(chosen)
	if auxiliary {
		result = strings.TrimSuffix(result, ")$")
		if len(chosen) > 0 {
			result += "|"
		}
		result += auxiliaryRunPattern + ")$"
	}
	return result
}

// runPatternChunks splits names, in order, into groups whose runPattern stays
// within maxRunPatternBytes; the first group also reserves room for the
// auxiliary alternatives. It always returns at least one (possibly empty)
// group, so an auxiliary-only package still gets its examples and fuzz seeds.
func runPatternChunks(names []string, auxiliary bool) [][]string {
	chunks := [][]string{nil}
	size := len(runPattern(nil, auxiliary))
	for _, name := range names {
		cost := len(regexp.QuoteMeta(name)) + 1
		current := chunks[len(chunks)-1]
		if len(current) > 0 && size+cost > maxRunPatternBytes {
			chunks = append(chunks, nil)
			size = len(runPattern(nil, false))
		}
		chunks[len(chunks)-1] = append(chunks[len(chunks)-1], name)
		size += cost
	}
	return chunks
}
