package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestTheBudgetFailsASlowTestAndListsTheSlowest(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"Action":"pass","Package":"p","Test":"TestFast","Elapsed":0.1}`,
		`{"Action":"pass","Package":"p","Test":"TestSlow","Elapsed":12}`,
		`{"Action":"pass","Package":"p","Test":"TestSlow/sub","Elapsed":11}`,
		`{"Action":"pass","Package":"p","Elapsed":12.5}`,
	}, "\n")
	var out bytes.Buffer
	if status := run(strings.NewReader(input), &out, 30*time.Second, 10*time.Second, 1); status != 1 {
		t.Fatalf("status %d, want 1:\n%s", status, &out)
	}
	if !strings.Contains(out.String(), "12s  p.TestSlow  OVER BUDGET") || !strings.Contains(out.String(), "11s  p.TestSlow/sub  OVER BUDGET") || strings.Contains(out.String(), "TestFast") {
		t.Fatalf("output:\n%s", &out)
	}
}

func TestAFailingTestShowsItsOutput(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"Action":"output","Package":"p","Test":"TestBroken","Output":"want 1, got 2\n"}`,
		`{"Action":"fail","Package":"p","Test":"TestBroken","Elapsed":0.1}`,
		`{"Action":"fail","Package":"p","Elapsed":0.2}`,
	}, "\n")
	var out bytes.Buffer
	if status := run(strings.NewReader(input), &out, 30*time.Second, 10*time.Second, 10); status != 1 {
		t.Fatalf("status %d, want 1", status)
	}
	if !strings.Contains(out.String(), "want 1, got 2") {
		t.Fatalf("output:\n%s", &out)
	}
}

func TestWithinBudgetPasses(t *testing.T) {
	t.Parallel()
	input := `{"Action":"pass","Package":"p","Test":"TestFast","Elapsed":0.1}` + "\n" + `{"Action":"pass","Package":"p","Elapsed":0.2}`
	var out bytes.Buffer
	if status := run(strings.NewReader(input), &out, 30*time.Second, 10*time.Second, 10); status != 0 {
		t.Fatalf("status %d:\n%s", status, &out)
	}
}

// Since Go 1.24 the compiler's errors are events of their own, about a build
// and not a package; the package's failure names the build.
func TestAPackageThatDoesNotBuildShowsTheCompilersErrors(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"ImportPath":"tb/broken [tb/broken.test]","Action":"build-output","Output":"# tb/broken [tb/broken.test]\n"}`,
		`{"ImportPath":"tb/broken [tb/broken.test]","Action":"build-output","Output":"broken/x_test.go:5:28: undefined: undefined\n"}`,
		`{"ImportPath":"tb/broken [tb/broken.test]","Action":"build-fail"}`,
		`{"Action":"start","Package":"tb/broken"}`,
		`{"Action":"output","Package":"tb/broken","Output":"FAIL\ttb/broken [build failed]\n"}`,
		`{"Action":"fail","Package":"tb/broken","Elapsed":0,"FailedBuild":"tb/broken [tb/broken.test]"}`,
	}, "\n")
	var out bytes.Buffer
	if status := run(strings.NewReader(input), &out, 30*time.Second, 10*time.Second, 10); status != 1 {
		t.Fatalf("status %d, want 1", status)
	}
	want := "--- tb/broken failed:\n# tb/broken [tb/broken.test]\nbroken/x_test.go:5:28: undefined: undefined\nFAIL\ttb/broken [build failed]\n"
	if !strings.Contains(out.String(), want) || strings.Count(out.String(), "undefined: undefined") != 1 {
		t.Fatalf("output:\n%s", &out)
	}
}

// A build that failed with no package to answer for it still fails the run
// and says why; one that only spoke (a linker's warning) is shown and passes.
func TestBuildOutputNoPackageAnswersForIsNotDropped(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lines  []string
		status int
		want   string
	}{
		"failed": {[]string{
			`{"ImportPath":"tb/dep","Action":"build-output","Output":"dep/x.go:1:1: syntax error\n"}`,
			`{"ImportPath":"tb/dep","Action":"build-fail"}`,
		}, 1, "--- building tb/dep failed:\ndep/x.go:1:1: syntax error\n"},
		"spoke": {[]string{
			`{"ImportPath":"tb/ok","Action":"build-output","Output":"ld: warning: something\n"}`,
			`{"Action":"pass","Package":"tb/ok","Elapsed":0.1}`,
		}, 0, "--- building tb/ok said:\nld: warning: something\n"},
	} {
		var out bytes.Buffer
		status := run(strings.NewReader(strings.Join(tc.lines, "\n")), &out, 30*time.Second, 10*time.Second, 10)
		if status != tc.status || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: status %d, want %d, output:\n%s", name, status, tc.status, &out)
		}
	}
}

// A test binary that times out fails its package with no failure of the test
// that hung: the panic and the goroutines are the output of a test that began
// and never finished.
func TestATestThatNeverFinishedShowsItsOutputWhenItsPackageFails(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"Action":"run","Package":"tb/slow","Test":"TestSkipped"}`,
		`{"Action":"output","Package":"tb/slow","Test":"TestSkipped","Output":"    x_test.go:12: no\n"}`,
		`{"Action":"skip","Package":"tb/slow","Test":"TestSkipped","Elapsed":0}`,
		`{"Action":"run","Package":"tb/slow","Test":"TestQuick"}`,
		`{"Action":"pass","Package":"tb/slow","Test":"TestQuick","Elapsed":0}`,
		`{"Action":"run","Package":"tb/slow","Test":"TestHang"}`,
		`{"Action":"output","Package":"tb/slow","Test":"TestHang","Output":"=== RUN   TestHang\n"}`,
		`{"Action":"run","Package":"tb/slow","Test":"TestHang/sub"}`,
		`{"Action":"output","Package":"tb/slow","Test":"TestHang/sub","Output":"panic: test timed out after 3s\n"}`,
		`{"Action":"output","Package":"tb/slow","Test":"TestHang/sub","Output":"\trunning tests:\n"}`,
		`{"Action":"output","Package":"tb/slow","Output":"FAIL\ttb/slow\t3.480s\n"}`,
		`{"Action":"fail","Package":"tb/slow","Elapsed":3.525}`,
		`{"Action":"run","Package":"tb/fine","Test":"TestElsewhere"}`,
		`{"Action":"pass","Package":"tb/fine","Elapsed":0.1}`,
	}, "\n")
	var out bytes.Buffer
	if status := run(strings.NewReader(input), &out, 30*time.Second, 10*time.Second, 10); status != 1 {
		t.Fatalf("status %d, want 1", status)
	}
	want := "--- tb/slow failed:\nFAIL\ttb/slow\t3.480s\n\n" +
		"--- tb/slow TestHang did not finish:\n=== RUN   TestHang\n\n" +
		"--- tb/slow TestHang/sub did not finish:\npanic: test timed out after 3s\n\trunning tests:\n\n"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("output:\n%s", &out)
	}
	for _, finished := range []string{"TestSkipped did not finish", "TestQuick did not finish", "TestElsewhere"} {
		if strings.Contains(out.String(), finished) {
			t.Fatalf("%q in the output:\n%s", finished, &out)
		}
	}
}

// The lists keep their shape: the job summary shows them as they are.
func TestTheListsPrintTimesToTheSamePrecision(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"Action":"pass","Package":"p","Test":"TestA","Elapsed":1.234}`,
		`{"Action":"pass","Package":"p","Test":"TestB","Elapsed":0.5}`,
		`{"Action":"pass","Package":"p","Elapsed":1.8}`,
		`{"Action":"pass","Package":"q","Elapsed":31}`,
	}, "\n")
	var out bytes.Buffer
	if status := run(strings.NewReader(input), &out, 30*time.Second, 10*time.Second, 1); status != 1 {
		t.Fatalf("status %d, want 1", status)
	}
	want := "Slowest tests (budget 10s each):\n     1.23s  p.TestA\nPackages (budget 30s each):\n       31s  q  OVER BUDGET\n      1.8s  p\n"
	if out.String() != want {
		t.Fatalf("output:\n%q\nwant:\n%q", out.String(), want)
	}
}
