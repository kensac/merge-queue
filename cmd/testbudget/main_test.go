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
