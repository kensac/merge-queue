package config_test

import (
	"errors"
	"flag"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
)

var update = flag.Bool("update", false, "rewrite docs/configuration.md")

const referencePath = "../../docs/configuration.md"

// The parser accepts the keys of the reference, so a key added there alone
// would be accepted and ignored. A date is no key's type: each key the
// parser reads refuses it by name.
func TestEveryDocumentedKeyIsRead(t *testing.T) {
	t.Parallel()
	for _, key := range config.Reference {
		t.Run(key.Table+"."+key.Name, func(t *testing.T) {
			t.Parallel()
			text := "[" + key.Table + "]\n" + key.Name + " = 1979-05-27\n"
			if key.Reasoned {
				text += key.Name + "_reason = \"why\"\n"
			}
			_, err := config.ParseTOML(text)
			var configError *config.Error
			if !errors.As(err, &configError) || !strings.Contains(err.Error(), "["+key.Table+"] "+key.Name+" ") {
				t.Fatalf("err = %v, want one refusing [%s] %s", err, key.Table, key.Name)
			}
		})
	}
}

func TestTheReferenceIsCurrent(t *testing.T) {
	t.Parallel()
	want := config.ReferenceMarkdown()
	if *update {
		if err := os.WriteFile(referencePath, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(referencePath)
	if err != nil || string(got) != want {
		t.Fatalf("docs/configuration.md is out of date: go test ./internal/config -run TestTheReferenceIsCurrent -update (%v)", err)
	}
}

func TestTheExampleUsesOnlyDocumentedKeys(t *testing.T) {
	t.Parallel()
	text, err := os.ReadFile("../../examples/merge-queue.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range undocumentedKeys(string(text)) {
		t.Errorf("the example sets %s, which the parser does not know", name)
	}
}

// undocumentedKeys is the keys a configuration sets, or shows commented out,
// that the parser does not know, as "[table] key".
func undocumentedKeys(text string) []string {
	var unknown []string
	table := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "#"))
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") && !strings.Contains(line, " ") {
			table = strings.Trim(line, "[]")
			continue
		}
		name, _, isKey := strings.Cut(line, " = ")
		if !isKey || strings.ContainsAny(name, " \"") || table == "" {
			continue
		}
		if !slices.Contains(config.Known()[table], name) {
			unknown = append(unknown, "["+table+"] "+name)
		}
	}
	return unknown
}
