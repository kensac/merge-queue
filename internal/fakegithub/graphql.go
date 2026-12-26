package fakegithub

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var alias = regexp.MustCompile(`(p\d+): pullRequest\(number: (\d+)\)`)

// contextsFirst is the page of a status check rollup a query asks for.
var contextsFirst = regexp.MustCompile(`contexts\(first: (\d+)\)`)

// graphql answers the three operations the queue sends: the open pull
// requests carrying a label, pull requests by number, and turning off
// auto-merge.
func (f *Fake) graphql(body []byte) answer {
	var request struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	decode(body, &request)
	contexts := f.PageSize
	if match := contextsFirst.FindStringSubmatch(request.Query); match != nil {
		contexts = min(contexts, atoi(match[1]))
	}
	switch {
	case strings.Contains(request.Query, "disablePullRequestAutoMerge"):
		id, _ := request.Variables["id"].(string)
		for _, pullRequest := range f.PullRequests {
			if pullRequest.nodeID() == id {
				pullRequest.AutoMerge = false
				return ok(map[string]any{"data": map[string]any{"disablePullRequestAutoMerge": map[string]any{}}})
			}
		}
		return ok(map[string]any{"errors": []any{map[string]string{"message": "no such pull request"}}})
	case strings.Contains(request.Query, "pullRequests(states: OPEN"):
		return ok(map[string]any{"data": map[string]any{"repository": map[string]any{
			"pullRequests": f.labelledPage(request.Variables, contexts),
		}}})
	case alias.MatchString(request.Query):
		repository := map[string]any{}
		for _, match := range alias.FindAllStringSubmatch(request.Query, -1) {
			number, _ := strconv.Atoi(match[2])
			if pullRequest := f.PullRequests[number]; pullRequest != nil {
				repository[match[1]] = f.node(pullRequest, contexts)
			} else {
				repository[match[1]] = nil
			}
		}
		return ok(map[string]any{"data": map[string]any{"repository": repository}})
	}
	f.t.Errorf("fake GitHub does not answer the GraphQL query %s", request.Query)
	return fail(400)
}

func (pullRequest *PullRequest) nodeID() string { return fmt.Sprintf("PR_%d", pullRequest.Number) }

func (f *Fake) labelledPage(variables map[string]any, contexts int) map[string]any {
	var wanted []string
	if labels, ok := variables["labels"].([]any); ok {
		for _, label := range labels {
			if name, ok := label.(string); ok {
				wanted = append(wanted, name)
			}
		}
	}
	var matching []*PullRequest
	for _, number := range slices.Sorted(maps.Keys(f.PullRequests)) {
		pullRequest := f.PullRequests[number]
		if pullRequest.State == "OPEN" && slices.ContainsFunc(pullRequest.Labels, func(label string) bool {
			return carries(wanted, label)
		}) {
			matching = append(matching, pullRequest)
		}
	}
	start := 0
	if cursor, ok := variables["cursor"].(string); ok {
		start, _ = strconv.Atoi(cursor)
	}
	end := min(len(matching), start+f.PageSize)
	nodes := make([]any, 0, end-start)
	for _, pullRequest := range matching[start:end] {
		nodes = append(nodes, f.node(pullRequest, contexts))
	}
	return map[string]any{
		"pageInfo": map[string]any{"hasNextPage": end < len(matching), "endCursor": strconv.Itoa(end)},
		"nodes":    nodes,
	}
}

// node is a pull request, with the first page of its last commit's status
// check rollup, of at most contexts. Its last commit is its head unless
// RollupCommit says otherwise.
func (f *Fake) node(pullRequest *PullRequest, contexts int) map[string]any {
	labels := make([]any, len(pullRequest.Labels))
	for i, label := range pullRequest.Labels {
		labels[i] = map[string]string{"name": label}
	}
	commit := pullRequest.Head
	if pullRequest.RollupCommit != "" {
		commit = pullRequest.RollupCommit
	}
	var rollup []any
	for _, checkRun := range f.Checks[commit] {
		rollup = append(rollup, map[string]any{
			"__typename": "CheckRun", "name": checkRun.Name, "status": strings.ToUpper(checkRun.Status),
			"conclusion": nullable(strings.ToUpper(checkRun.Conclusion)), "detailsUrl": checkRun.DetailsURL,
			"startedAt": checkRun.StartedAt, "completedAt": nullable(checkRun.CompletedAt), "databaseId": checkRun.ID,
			"checkSuite": map[string]any{"app": map[string]any{"databaseId": checkRun.App.ID}},
		})
	}
	for _, status := range f.Statuses[commit] {
		rollup = append(rollup, map[string]any{
			"__typename": "StatusContext", "context": status.Context, "state": strings.ToUpper(status.State),
			"targetUrl": status.TargetURL, "createdAt": status.UpdatedAt,
		})
	}
	var autoMerge any
	if pullRequest.AutoMerge {
		autoMerge = map[string]string{"enabledAt": "2026-01-01T00:00:00Z"}
	}
	return map[string]any{
		"id": pullRequest.nodeID(), "number": pullRequest.Number, "state": pullRequest.State, "isDraft": pullRequest.Draft,
		"baseRefName": pullRequest.Base, "headRefName": pullRequest.HeadRef, "headRefOid": pullRequest.Head,
		"title": pullRequest.Title, "body": pullRequest.Body,
		"url":              fmt.Sprintf("https://github.com/%s/pull/%d", Repository, pullRequest.Number),
		"autoMergeRequest": autoMerge,
		"author":           map[string]string{"login": pullRequest.Author},
		"headRepository":   map[string]string{"nameWithOwner": pullRequest.HeadRepo},
		"labels":           map[string]any{"nodes": labels},
		"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
			"oid": commit,
			"statusCheckRollup": map[string]any{"contexts": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": len(rollup) > contexts}, "nodes": rollup[:min(len(rollup), contexts)],
			}},
		}}}},
	}
}

func nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}
