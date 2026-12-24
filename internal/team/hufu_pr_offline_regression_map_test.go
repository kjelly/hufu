package team

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	regressionMapTest    = regexp.MustCompile("`(Test[A-Za-z0-9_]+)(?:/([^`]+))?`")
	regressionMapPackage = regexp.MustCompile("`((?:internal|\\.agent-teams)/[^`]+)`")
	contractsCommand     = regexp.MustCompile(`"(go test [^"]*)"`)
	contractsPackage     = regexp.MustCompile(`\./[^\s']+`)
	contractsRun         = regexp.MustCompile(`-run '([^']*)'`)
	contractsSkip        = regexp.MustCompile(`-skip '([^']*)'`)
)

// TestHufuPROfflineRegressionMapRunsInContracts keeps the case map of issue
// #296 true: every test it names exists in the package the row states, every
// named subtest is declared there, and `mise run test-contracts` selects it.
func TestHufuPROfflineRegressionMapRunsInContracts(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	document, err := os.ReadFile(filepath.Join(root, "docs", "reference", "hufu-pr-offline-regression.md"))
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := os.ReadFile(filepath.Join(root, ".mise.toml"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(tasks), "[tasks.test-contracts]")
	if !found {
		t.Fatal(".mise.toml has no test-contracts task")
	}
	section, _, _ = strings.Cut(section, "\n[")
	type selection struct{ run, skip *regexp.Regexp }
	selected := map[string][]selection{}
	for _, command := range contractsCommand.FindAllStringSubmatch(section, -1) {
		var filter selection
		if match := contractsRun.FindStringSubmatch(command[1]); match != nil {
			filter.run = regexp.MustCompile(match[1])
		}
		if match := contractsSkip.FindStringSubmatch(command[1]); match != nil {
			filter.skip = regexp.MustCompile(match[1])
		}
		for _, pkg := range contractsPackage.FindAllString(command[1], -1) {
			selected[strings.TrimPrefix(pkg, "./")] = append(selected[strings.TrimPrefix(pkg, "./")], filter)
		}
	}
	sources := map[string]string{}
	packageSource := func(pkg string) string {
		if source, ok := sources[pkg]; ok {
			return source
		}
		files, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pkg), "*_test.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("package %s has no test files (%v)", pkg, err)
		}
		var all strings.Builder
		for _, file := range files {
			content, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			all.Write(content)
			all.WriteByte('\n')
		}
		sources[pkg] = all.String()
		return sources[pkg]
	}
	rows := 0
	for line := range strings.SplitSeq(string(document), "\n") {
		names := regressionMapTest.FindAllStringSubmatch(line, -1)
		if !strings.HasPrefix(line, "|") || len(names) == 0 {
			continue
		}
		pkg := regressionMapPackage.FindStringSubmatch(line)
		if pkg == nil {
			t.Errorf("row names a test without its package: %s", line)
			continue
		}
		rows++
		source := packageSource(pkg[1])
		for _, name := range names {
			if !strings.Contains(source, "\nfunc "+name[1]+"(t *testing.T) {") {
				t.Errorf("%s does not declare %s", pkg[1], name[1])
				continue
			}
			if name[2] != "" && !strings.Contains(source, strconv.Quote(name[2])) {
				t.Errorf("%s declares no subtest %q for %s", pkg[1], name[2], name[1])
			}
			runs := false
			for _, filter := range selected[pkg[1]] {
				if (filter.run == nil || filter.run.MatchString(name[1])) && (filter.skip == nil || !filter.skip.MatchString(name[1])) {
					runs = true
				}
			}
			if !runs {
				t.Errorf("mise run test-contracts does not select %s in %s", name[1], pkg[1])
			}
		}
	}
	if rows < 20 {
		t.Fatalf("the case map lists %d rows; the table format changed", rows)
	}
}
