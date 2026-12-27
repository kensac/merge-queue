// Command testbudget reads `go test -json` on stdin, prints each failing
// test's output, why a package failed to build, the output of a test that
// never finished, the slowest tests, and each package's time, and fails when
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

const (
	// initialLineBytes is the buffer a line of go test -json is first read
	// into: enough for nearly every event, so the buffer seldom grows.
	initialLineBytes = 1 << 20
	// maxLineBytes is the longest line accepted. An event holds one line of
	// a test's output, and a test that logs a whole response or a diff on
	// one line stays far below this; a longer line ends the reading with an
	// error, which fails the run.
	maxLineBytes = 16 << 20
	// precision is what a printed time is rounded to: finer than any budget,
	// coarse enough to read down a column.
	precision = 10 * time.Millisecond
)

// event is one line of go test -json (cmd/test2json), and since Go 1.24 of
// the build's output too.
type event struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
	// ImportPath names the build a "build-output" or "build-fail" event
	// belongs to; such an event has no Package.
	ImportPath string
	// FailedBuild, on a package's "fail", is the ImportPath of the build
	// that failed it.
	FailedBuild string
}

// subject is what an event is about: a test, or with no Test its package.
type subject struct{ pkg, test string }

func (s subject) String() string {
	if s.test == "" {
		return s.pkg
	}
	return s.pkg + " " + s.test
}

type timing struct {
	name    string
	elapsed time.Duration
}

// results is what a run of go test said, as the report needs it.
type results struct {
	tests, packages []timing
	output          map[subject][]string
	// failed are the tests and packages that failed, in the order they did.
	failed []subject
	// started are the tests that began, in the order they did, and finished
	// those that passed, failed or were skipped. A test that began and never
	// finished is where a package that timed out or crashed was.
	started  []subject
	finished map[subject]bool
	// builds is each build's output by its ImportPath, buildOrder the order
	// they first spoke in, failedBuilds the packages' builds that failed, and
	// brokenBuilds those go test said failed.
	builds       map[string][]string
	buildOrder   []string
	failedBuilds map[subject]string
	brokenBuilds map[string]bool
}

func main() {
	packageBudget := flag.Duration("package", 30*time.Second, "the longest a package's tests may take")
	testBudget := flag.Duration("test", 10*time.Second, "the longest one test or subtest may take")
	slowest := flag.Int("slowest", 10, "how many of the slowest tests to list")
	flag.Parse()
	os.Exit(run(os.Stdin, os.Stdout, *packageBudget, *testBudget, *slowest))
}

func run(input io.Reader, out io.Writer, packageBudget, testBudget time.Duration, slowest int) int {
	r := results{
		output: map[subject][]string{}, finished: map[subject]bool{},
		builds: map[string][]string{}, failedBuilds: map[subject]string{}, brokenBuilds: map[string]bool{},
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, initialLineBytes), maxLineBytes)
	for scanner.Scan() {
		var e event
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			// Not JSON: something other than go test wrote to the pipe.
			// Show it rather than lose it.
			fmt.Fprintln(out, scanner.Text())
			continue
		}
		r.record(e)
	}
	failed := r.reportFailures(out)
	byTime := func(list []timing) {
		slices.SortFunc(list, func(a, b timing) int { return cmp.Compare(b.elapsed, a.elapsed) })
	}
	byTime(r.tests)
	byTime(r.packages)
	fmt.Fprintf(out, "Slowest tests (budget %s each):\n", testBudget)
	failed = list(out, r.tests, testBudget, slowest) || failed
	fmt.Fprintf(out, "Packages (budget %s each):\n", packageBudget)
	failed = list(out, r.packages, packageBudget, len(r.packages)) || failed
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(out, "reading go test -json:", err)
		failed = true
	}
	if failed {
		return 1
	}
	return 0
}

func (r *results) record(e event) {
	s := subject{e.Package, e.Test}
	switch e.Action {
	case "build-output", "build-fail":
		if _, seen := r.builds[e.ImportPath]; !seen {
			r.buildOrder = append(r.buildOrder, e.ImportPath)
			r.builds[e.ImportPath] = nil
		}
		if e.Action == "build-fail" {
			r.brokenBuilds[e.ImportPath] = true
		} else {
			r.builds[e.ImportPath] = append(r.builds[e.ImportPath], e.Output)
		}
	case "output":
		r.output[s] = append(r.output[s], e.Output)
	case "run":
		r.started = append(r.started, s)
	case "skip":
		r.finished[s] = true
	case "pass", "fail":
		r.finished[s] = true
		if e.Action == "fail" {
			r.failed = append(r.failed, s)
			if e.FailedBuild != "" {
				r.failedBuilds[s] = e.FailedBuild
			}
		}
		elapsed := time.Duration(e.Elapsed * float64(time.Second))
		if e.Test == "" {
			r.packages = append(r.packages, timing{e.Package, elapsed})
		} else {
			r.tests = append(r.tests, timing{e.Package + "." + e.Test, elapsed})
		}
	}
}

// reportFailures prints why the run failed and reports whether it did: each
// failed test's output; under a failed package the compiler's errors, when
// it did not build, and the output of each test that began and never
// finished, which is where a timeout's "panic: test timed out" and its
// goroutines are; and the output of a build no package answered for.
func (r *results) reportFailures(out io.Writer) (failed bool) {
	claimed := map[string]bool{}
	for _, s := range r.failed {
		failed = true
		// The compiler's errors come first: they are why the package failed.
		compiler := ""
		if build, didNotBuild := r.failedBuilds[s]; didNotBuild {
			claimed[build] = true
			compiler = strings.Join(r.builds[build], "")
		}
		fmt.Fprintf(out, "--- %s failed:\n%s%s\n", s, compiler, strings.Join(r.output[s], ""))
		if s.test != "" {
			continue
		}
		for _, test := range r.started {
			if test.pkg == s.pkg && !r.finished[test] {
				fmt.Fprintf(out, "--- %s did not finish:\n%s\n", test, strings.Join(r.output[test], ""))
			}
		}
	}
	for _, build := range r.buildOrder {
		if claimed[build] {
			continue
		}
		// A build that did not fail may still have spoken (a linker's
		// warning): show it, and fail only for one that did.
		says := "said"
		if r.brokenBuilds[build] {
			says, failed = "failed", true
		}
		fmt.Fprintf(out, "--- building %s %s:\n%s\n", build, says, strings.Join(r.builds[build], ""))
	}
	return failed
}

// list prints the timings, each marked when over the budget, and reports
// whether any is. Only the first shown are printed, and those over budget.
func list(out io.Writer, timings []timing, budget time.Duration, shown int) (over bool) {
	for i, t := range timings {
		mark := ""
		if t.elapsed > budget {
			mark = "  OVER BUDGET"
			over = true
		}
		if i < shown || mark != "" {
			fmt.Fprintf(out, "  %8s  %s%s\n", t.elapsed.Round(precision), t.name, mark)
		}
	}
	return over
}
