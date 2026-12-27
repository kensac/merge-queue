package config_test

import (
	"flag"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
)

var update = flag.Bool("update", false, "rewrite docs/configuration.md")

const referencePath = "../../docs/configuration.md"

func TestEveryKeyIsDocumented(t *testing.T) {
	t.Parallel()
	documented := map[string]bool{}
	for _, key := range config.Reference {
		documented[key.Table+"."+key.Name] = true
		if key.Reasoned {
			documented[key.Table+"."+key.Name+"_reason"] = true
		}
	}
	for table, keys := range config.Known() {
		for _, key := range keys {
			if !documented[table+"."+key] {
				t.Errorf("[%s] %s is not in internal/config/reference.go", table, key)
			}
			delete(documented, table+"."+key)
		}
	}
	for key := range documented {
		t.Errorf("%s is documented but the parser does not know it", key)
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
