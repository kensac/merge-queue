package fakegithub

import (
	"net/url"
	"regexp"
)

// ActionRepository is the repository the queue's action is released from,
// which `init` asks for the commit of a release.
const ActionRepository = "kensac/merge-queue"

// Setup is what GitHub answers about a repository's settings, which `init`
// and `doctor` read. Its zero value is a public repository with Actions on,
// every action allowed, no Actions policy and no secret.
type Setup struct {
	Private bool
	// ActionsDisabled: Actions is off for the repository.
	ActionsDisabled bool
	// AllowedActions is the repository's allowed_actions; "" is "all".
	AllowedActions string
	// Unreadable: the settings (Actions permissions, policies, secrets)
	// answer 403, as they do a token without admin access.
	Unreadable bool
	Policies   []Policy
	// Secrets names the repository's Actions secrets.
	Secrets []string
	// OrganizationSecrets names the secrets its organisation shares with it;
	// with none, the repository is a user account's.
	OrganizationSecrets []string
	// Releases is the action's releases, each tag's commit; LatestRelease is
	// the tag of the latest.
	Releases      map[string]string
	LatestRelease string
}

// Policy is an Actions policy restricting the events workflows may run on.
type Policy struct {
	Name        string
	Enforcement string
	// Include lists the workflow paths it applies to.
	Include       []string
	Exclude       []string
	AllowedEvents []string
}

func init() {
	action := func(method, pattern string, handle func(*Fake, []string, url.Values, []byte) answer) route {
		return route{method, regexp.MustCompile("^/repos/" + ActionRepository + pattern + "$"), handle}
	}
	routes = append(routes,
		r("GET", ``, (*Fake).getRepository),
		r("GET", `/actions/permissions`, (*Fake).getActionsPermissions),
		r("GET", `/actions/policies`, (*Fake).listPolicies),
		r("GET", `/actions/policies/(\d+)`, (*Fake).getPolicy),
		r("GET", `/actions/secrets/([^/]+)`, (*Fake).getSecret),
		r("GET", `/actions/organization-secrets`, (*Fake).listOrganizationSecrets),
		action("GET", `/releases/latest`, (*Fake).latestRelease),
		action("GET", `/commits/([^/]+)`, (*Fake).releaseCommit),
	)
}

func (f *Fake) getRepository(_ []string, _ url.Values, _ []byte) answer {
	return ok(map[string]any{"full_name": Repository, "default_branch": "main", "private": f.Setup.Private})
}

func (f *Fake) getActionsPermissions(_ []string, _ url.Values, _ []byte) answer {
	if f.Setup.Unreadable {
		return fail(403)
	}
	allowed := f.Setup.AllowedActions
	if allowed == "" {
		allowed = "all"
	}
	return ok(map[string]any{"enabled": !f.Setup.ActionsDisabled, "allowed_actions": allowed})
}

// GitHub lists policies without their rules; each is read on its own.
func (f *Fake) listPolicies(_ []string, _ url.Values, _ []byte) answer {
	if f.Setup.Unreadable {
		return fail(403)
	}
	policies := []any{}
	for i, policy := range f.Setup.Policies {
		policies = append(policies, map[string]any{"id": i + 1, "name": policy.Name, "enforcement": policy.Enforcement})
	}
	return ok(map[string]any{"total_count": len(policies), "policies": policies})
}

func (f *Fake) getPolicy(match []string, _ url.Values, _ []byte) answer {
	index := atoi(match[1]) - 1
	if f.Setup.Unreadable || index < 0 || index >= len(f.Setup.Policies) {
		return fail(404)
	}
	policy := f.Setup.Policies[index]
	return ok(map[string]any{
		"id": index + 1, "name": policy.Name, "enforcement": policy.Enforcement,
		"conditions": map[string]any{"workflow_path": map[string]any{"include": policy.Include, "exclude": policy.Exclude}},
		"rules": []any{map[string]any{"type": "restrict_action_events",
			"parameters": map[string]any{"allowed_events": policy.AllowedEvents}}},
	})
}

func (f *Fake) getSecret(match []string, _ url.Values, _ []byte) answer {
	if f.Setup.Unreadable {
		return fail(403)
	}
	for _, name := range f.Setup.Secrets {
		if name == match[1] {
			return ok(map[string]any{"name": name})
		}
	}
	return fail(404)
}

// GitHub refuses the question for a repository no organisation owns
// (measured 2026-12-27: 422).
func (f *Fake) listOrganizationSecrets(_ []string, _ url.Values, _ []byte) answer {
	if len(f.Setup.OrganizationSecrets) == 0 {
		return fail(422)
	}
	secrets := []any{}
	for _, name := range f.Setup.OrganizationSecrets {
		secrets = append(secrets, map[string]any{"name": name})
	}
	return ok(map[string]any{"total_count": len(secrets), "secrets": secrets})
}

func (f *Fake) latestRelease(_ []string, _ url.Values, _ []byte) answer {
	if f.Setup.LatestRelease == "" {
		return fail(404)
	}
	return ok(map[string]any{"tag_name": f.Setup.LatestRelease})
}

func (f *Fake) releaseCommit(match []string, _ url.Values, _ []byte) answer {
	sha, released := f.Setup.Releases[match[1]]
	if !released {
		return fail(422)
	}
	return ok(map[string]any{"sha": sha})
}
