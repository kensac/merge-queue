// Command testbudget reads `go test -json` on stdin, prints each failing
// test's output, the slowest tests, and each package's time, and fails when
// a test fails or a package or test takes longer than its budget.
//
//	go test -json ./... | go run ./cmd/testbudget -package 30s -test 10s
//
// The budgets keep the suite fast: a test that grows past them has to be made
// faster, split, or moved to the scheduled long run, on purpose.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

type event struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
}

type timing struct {
	name    string
	elapsed time.Duration
}

func main() {
	packageBudget := flag.Duration("package", 30*time.Second, "the longest a package's tests may take")
	testBudget := flag.Duration("test", 10*time.Second, "the longest one test or subtest may take")
	slowest := flag.Int("slowest", 10, "how many of the slowest tests to list")
	flag.Parse()
	os.Exit(run(os.Stdin, os.Stdout, *packageBudget, *testBudget, *slowest))
}

func run(input io.Reader, out io.Writer, packageBudget, testBudget time.Duration, slowest int) int {
	var tests, packages []timing
	output := map[string][]string{}
	var failed []string
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for scanner.Scan() {
		var e event
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			// Not JSON: a build failure's message. Show it.
			fmt.Fprintln(out, scanner.Text())
			continue
		}
		key := e.Package + " " + e.Test
		elapsed := time.Duration(e.Elapsed * float64(time.Second))
		switch e.Action {
		case "output":
			output[key] = append(output[key], e.Output)
		case "pass", "fail":
			if e.Action == "fail" {
				failed = append(failed, key)
			}
			if e.Test == "" {
				packages = append(packages, timing{e.Package, elapsed})
			} else {
				tests = append(tests, timing{e.Package + "." + e.Test, elapsed})
			}
		}
	}
	status := 0
	for _, key := range failed {
		fmt.Fprintf(out, "--- %s failed:\n%s\n", key, strings.Join(output[key], ""))
		status = 1
	}
	byTime := func(list []timing) {
		slices.SortFunc(list, func(a, b timing) int { return cmp.Compare(b.elapsed, a.elapsed) })
	}
	byTime(tests)
	byTime(packages)
	fmt.Fprintf(out, "Slowest tests (budget %s each):\n", testBudget)
	for i, test := range tests {
		over := ""
		if test.elapsed > testBudget {
			over = "  OVER BUDGET"
			status = 1
		}
		if i < slowest || over != "" {
			fmt.Fprintf(out, "  %8s  %s%s\n", test.elapsed.Round(10*time.Millisecond), test.name, over)
		}
	}
	fmt.Fprintf(out, "Packages (budget %s each):\n", packageBudget)
	for _, p := range packages {
		over := ""
		if p.elapsed > packageBudget {
			over = "  OVER BUDGET"
			status = 1
		}
		fmt.Fprintf(out, "  %8s  %s%s\n", p.elapsed.Round(10*time.Millisecond), p.name, over)
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(out, "reading go test -json:", err)
		status = 1
	}
	return status
}
