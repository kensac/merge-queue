package config_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
)

// A name the parser does not know is refused with what was most likely
// meant, so a typo is put right from the message alone.
func TestAnUnknownNameSaysWhatWasMeant(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		text string
		says []string
	}{
		"a misspelt key": {
			checksSection + "[queue]\nlable = \"x\"\n",
			[]string{`unknown keys in [queue]: "lable" (did you mean "label"?)`},
		},
		"a key in another case": {
			checksSection + "[queue]\nBase = \"trunk\"\n",
			[]string{`"Base" (did you mean "base"?)`},
		},
		"a singular for a plural": {
			"[checks]\nworkflow = [\"ci.yml\"]\n",
			[]string{`unknown keys in [checks]: "workflow" (did you mean "workflows"?)`},
		},
		"a key under the wrong table": {
			checksSection + "[queue]\nmax_batch_size = 3\n",
			[]string{`unknown keys in [queue]: "max_batch_size" (a [capacity] key)`},
		},
		"a key two tables have": {
			checksSection + "[notify]\nlabel = \"x\"\n",
			[]string{`"label" (a [dashboard] and [queue] key)`},
		},
		"a key nothing resembles": {
			checksSection + "[queue]\nzzz = 1\n",
			[]string{`unknown keys in [queue]: "zzz"`},
		},
		"a misspelt table": {
			checksSection + "[batch]\nadaptive = true\n",
			[]string{`unknown sections: "batch" (did you mean "batching"?)`},
		},
		"a key above every table": {
			"workflows = [\"ci.yml\"]\n",
			[]string{"workflows is set outside any table: it is a [checks] key, so put it under a [checks] line"},
		},
		"a key of two tables above every table": {
			"label = \"x\"\n" + checksSection,
			[]string{"label is set outside any table: it is a [dashboard] or [queue] key, so put it under a [dashboard] or [queue] line"},
		},
		"an unknown key above every table": {
			"zzz = 1\n" + checksSection,
			[]string{"zzz is set outside any table: every key goes under its table's line"},
		},
		"every unknown name at once": {
			checksSection + "retrys = 1\n[queue]\nlable = \"x\"\n[notifi]\n",
			[]string{`"notifi" (did you mean "notify"?)`, `[checks]: "retrys" (did you mean "retries"?)`, `[queue]: "lable"`},
		},
		"a list written as one string": {
			"[checks]\nworkflows = \"ci.yml\"\n",
			[]string{`[checks] workflows must be a list of strings: write workflows = ["ci.yml"]`},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := config.ParseTOML(tc.text)
			var configError *config.Error
			if !errors.As(err, &configError) {
				t.Fatalf("err = %v, want a configuration error", err)
			}
			for _, says := range tc.says {
				if !strings.Contains(err.Error(), says) {
					t.Errorf("err = %v, want it to say %q", err, says)
				}
			}
		})
	}
}

// A suggestion is only made when most of the name matches: "zzz" above is
// near nothing, and neither is a name sharing a letter or two with a key.
func TestNoSuggestionIsAGuess(t *testing.T) {
	t.Parallel()
	_, err := config.ParseTOML(checksSection + "[queue]\ntimeout = 5\n[dashboard]\ncolour = \"red\"\n")
	if err == nil || strings.Contains(err.Error(), "did you mean") {
		t.Fatalf("err = %v, want no suggestion", err)
	}
}
