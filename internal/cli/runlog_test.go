package cli_test

import (
	"strings"
	"testing"
)

// The runner reads a workflow command anywhere it finds "##[name]" and in
// any line starting "::name::". Nothing Main prints is one, whatever text it
// was given to print: here an action and a configuration path, as a
// conflicting file's name or an issue's title would be in a reconcile's log.
func TestNothingPrintedIsAWorkflowCommand(t *testing.T) {
	code, _, stderr := run(t, t.TempDir(), nil, "x##[add-mask]e")
	if code != 2 || !strings.Contains(stderr, `unknown action "x## [add-mask]e"`) {
		t.Errorf("code = %d, stderr = %q", code, stderr)
	}
	code, stdout, _ := run(t, t.TempDir(), nil, "check-setup", "--config", "a\n \t::error::b\n##[warning]c::d\r::debug::e")
	if code != 1 || !strings.HasPrefix(stdout, "Error: a\n \t: :error::b\n## [warning]c::d\r: :debug::e: ") {
		t.Errorf("code = %d, stdout = %q", code, stdout)
	}
	for _, output := range []string{stdout, stderr} {
		for line := range strings.FieldsFuncSeq(output, func(r rune) bool { return r == '\n' || r == '\r' }) {
			if strings.Contains(line, "##[") || strings.HasPrefix(strings.TrimSpace(line), "::") {
				t.Errorf("the runner would read a command in %q", line)
			}
		}
	}
}
