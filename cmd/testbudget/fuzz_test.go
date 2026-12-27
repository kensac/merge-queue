package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The budget reads whatever `go test -json` and the build before it print:
// events, compiler errors, a panic's trace. Whatever it reads, it reports
// and answers with a status; it never passes a run in which something
// failed, and it shows every line that is not an event.
func FuzzRun(f *testing.F) {
	f.Add(`{"Action":"pass","Package":"p","Test":"TestFast","Elapsed":0.1}` + "\n" + `{"Action":"pass","Package":"p","Elapsed":0.2}`)
	f.Add(`{"Action":"output","Package":"p","Test":"T","Output":"want 1\n"}` + "\n" + `{"Action":"fail","Package":"p","Test":"T","Elapsed":1e300}`)
	f.Add("# p\n./a.go:1:1: syntax error\nFAIL\tp [build failed]")
	f.Add(`{"Action":"fail","Elapsed":-1}` + "\n" + `null` + "\n" + `[]` + "\n" + `{"Action":7}` + "\n" + `{"Elapsed":"1"}`)
	f.Add("")
	f.Fuzz(func(t *testing.T, input string) {
		var out bytes.Buffer
		status := run(strings.NewReader(input), &out, 30*time.Second, 10*time.Second, 3)
		if status != 0 && status != 1 {
			t.Fatalf("status %d", status)
		}
		for _, line := range strings.Split(input, "\n") {
			line = strings.TrimSuffix(line, "\r")
			var e event
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				if !strings.Contains(out.String(), line) {
					t.Fatalf("a line that is no event was not shown: %q\n%s", line, &out)
				}
				continue
			}
			if e.Action == "fail" && status == 0 {
				t.Fatalf("passed a run in which %q failed:\n%s", e.Package+" "+e.Test, &out)
			}
		}
	})
}
