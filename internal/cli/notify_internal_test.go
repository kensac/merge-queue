package cli

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

func TestNotifySecretsComeFromTheNamedVariables(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML("[checks]\nworkflows = [\"ci.yml\"]\n[notify]\nslack = \"SLACK\"\nntfy = \"NTFY\"\n" +
		"ntfy_token = \"NTFY_TOKEN\"\nwebhook = \"HOOK\"\nwebhook_secret = \"HOOK_SECRET\"\nevents = [\"landed\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"SLACK": "https://slack", "NTFY": "https://ntfy", "NTFY_TOKEN": "tk",
		"HOOK": "https://hook", "HOOK_SECRET": "shh"}
	n := notifierOf(&c, Env{Getenv: func(name string) string { return env[name] }}, "o/r")
	want := []notify.Destination{
		{Kind: notify.Slack, Variable: "SLACK", URL: "https://slack"},
		{Kind: notify.Ntfy, Variable: "NTFY", URL: "https://ntfy", TokenVariable: "NTFY_TOKEN", Token: "tk"},
		{Kind: notify.Webhook, Variable: "HOOK", URL: "https://hook", SecretVariable: "HOOK_SECRET", Secret: "shh"},
	}
	if n.Repository != "o/r" || len(n.Events) != 1 || len(n.Destinations) != len(want) {
		t.Fatalf("notifier = %+v", n)
	}
	for i, destination := range want {
		if n.Destinations[i] != destination {
			t.Errorf("destination %d = %+v, want %+v", i, n.Destinations[i], destination)
		}
	}
}
