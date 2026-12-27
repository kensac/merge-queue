package config_test

import (
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
)

// A refused configuration says which key is wrong and how to put it right,
// to someone who has only the message and the reference.
func TestARefusalSaysWhereTheMistakeIsAndWhatToDo(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		text string
		says []string
	}{
		"a key under the wrong heading": {
			checksSection + "[queue]\nmax_batch_size = 3\nlable = \"x\"\n",
			[]string{`"lable", "max_batch_size" (a [capacity] key)`, "docs/configuration.md"},
		},
		"an unknown section": {checksSection + "[batch]\n", []string{`"batch"; known: admission, batching, capacity`}},
		"zero, the default the reference shows": {
			checksSection + "retries = 0\nretries_reason = \"x\"\n",
			[]string{"[checks] retries must be a positive integer, not 0; leave it out for the default"},
		},
		"a wait with no unit": {
			checksSection + "[batching]\nwait = 10\nwait_reason = \"x\"\n",
			[]string{`[batching] wait must be a duration in quotes, like "5m", not 10`},
		},
		"no batch branch prefix": {
			checksSection + "[queue]\nbatch_branch_prefix = \"\"\n",
			[]string{"[queue] batch_branch_prefix must not be empty"},
		},
		"a state branch under the batch prefix": {
			checksSection + "[queue]\nstate_branch = \"merge-queue/batch-state\"\n",
			[]string{`[queue] state_branch "merge-queue/batch-state" starts with batch_branch_prefix "merge-queue/batch-"`},
		},
		"labels differing only in case": {
			checksSection + "[queue]\nlabel = \"Ready\"\nhotfix_label = \"ready\"\n",
			[]string{"[queue] label and hotfix_label must differ", "without regard to case"},
		},
		"workflows by something other than file name": {
			"[checks]\nworkflows = []\n", []string{"by file name in .github/workflows", `["ci.yml"]`},
		},
		"a misspelt author association": {
			checksSection + "[queue]\ncommand_associations = [\"OWNER\", \"COLABORATOR\"]\n",
			[]string{`[queue] command_associations: "COLABORATOR" is none of OWNER, MEMBER, COLLABORATOR`},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := config.ParseTOML(tc.text)
			if err == nil {
				t.Fatal("the configuration was accepted")
			}
			for _, says := range tc.says {
				if !strings.Contains(err.Error(), says) {
					t.Errorf("err = %v, want it to say %q", err, says)
				}
			}
		})
	}
}

// Author associations are matched without regard to case, as before.
func TestAuthorAssociationsInAnyCaseAreAccepted(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "[queue]\ncommand_associations = [\"owner\", \"Contributor\"]\n")
	if err != nil || c.CommandAssociations[0] != "OWNER" || c.CommandAssociations[1] != "CONTRIBUTOR" {
		t.Fatalf("associations = %v, err = %v", c.CommandAssociations, err)
	}
}
