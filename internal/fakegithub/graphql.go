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

// graphql answers the three operations the queue sends: the open pull
// requests carrying a label, pull requests by number, and turning off
// auto-merge.
func (f *Fake) graphql(body []byte) answer {
	var request struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	decode(body, &request)
	switch {
	case strings.Contains(request.Query, "disablePullRequestAutoMerge"):
		id, _ := request.Variables["id"].(string)
		for _, pr := range f.PRs {
			if pr.nodeID() == id {
				pr.AutoMerge = false
				return ok(map[string]any{"data": map[string]any{"disablePullRequestAutoMerge": map[string]any{}}})
			}
		}
		return ok(map[string]any{"errors": []any{map[string]string{"message": "no such pull request"}}})
	case strings.Contains(request.Query, "pullRequests(states: OPEN"):
		return ok(map[string]any{"data": map[string]any{"repository": map[string]any{
			"pullRequests": f.labelledPage(request.Variables),
		}}})
	case alias.MatchString(request.Query):
		repository := map[string]any{}
		for _, match := range alias.FindAllStringSubmatch(request.Query, -1) {
			number, _ := strconv.Atoi(match[2])
			if pr := f.PRs[number]; pr != nil {
				repository[match[1]] = f.node(pr)
			} else {
				repository[match[1]] = nil
			}
		}
		return ok(map[string]any{"data": map[string]any{"repository": repository}})
	}
	f.t.Errorf("fake GitHub does not answer the GraphQL query %s", request.Query)
	return fail(400)
}

func (pr *PR) nodeID() string { return fmt.Sprintf("PR_%d", pr.Number) }

func (f *Fake) labelledPage(variables map[string]any) map[string]any {
	var wanted []string
	if labels, ok := variables["labels"].([]any); ok {
		for _, label := range labels {
			if name, ok := label.(string); ok {
				wanted = append(wanted, name)
			}
		}
	}
	var matching []*PR
	for _, number := range slices.Sorted(maps.Keys(f.PRs)) {
		pr := f.PRs[number]
		if pr.State == "OPEN" && slices.ContainsFunc(pr.Labels, func(label string) bool {
			return slices.Contains(wanted, label)
		}) {
			matching = append(matching, pr)
		}
	}
	start := 0
	if cursor, ok := variables["cursor"].(string); ok {
		start, _ = strconv.Atoi(cursor)
	}
	end := min(len(matching), start+f.PageSize)
	nodes := make([]any, 0, end-start)
	for _, pr := range matching[start:end] {
		nodes = append(nodes, f.node(pr))
	}
	return map[string]any{
		"pageInfo": map[string]any{"hasNextPage": end < len(matching), "endCursor": strconv.Itoa(end)},
		"nodes":    nodes,
	}
}

func (f *Fake) node(pr *PR) map[string]any {
	labels := make([]any, len(pr.Labels))
	for i, label := range pr.Labels {
		labels[i] = map[string]string{"name": label}
	}
	var contexts []any
	for _, run := range f.Checks[pr.Head] {
		contexts = append(contexts, map[string]any{
			"__typename": "CheckRun", "name": run.Name, "status": strings.ToUpper(run.Status),
			"conclusion": nullable(strings.ToUpper(run.Conclusion)), "detailsUrl": run.DetailsURL,
			"startedAt": run.StartedAt, "completedAt": nullable(run.CompletedAt), "databaseId": run.ID,
			"checkSuite": map[string]any{"app": map[string]any{"databaseId": run.App.ID}},
		})
	}
	for _, status := range f.Statuses[pr.Head] {
		contexts = append(contexts, map[string]any{
			"__typename": "StatusContext", "context": status.Context, "state": strings.ToUpper(status.State),
			"targetUrl": status.TargetURL, "createdAt": status.UpdatedAt,
		})
	}
	var autoMerge any
	if pr.AutoMerge {
		autoMerge = map[string]string{"enabledAt": "2026-01-01T00:00:00Z"}
	}
	return map[string]any{
		"id": pr.nodeID(), "number": pr.Number, "state": pr.State, "isDraft": pr.Draft,
		"baseRefName": pr.Base, "headRefName": pr.HeadRef, "headRefOid": pr.Head,
		"title": pr.Title, "body": pr.Body,
		"url":              fmt.Sprintf("https://github.com/%s/pull/%d", Repository, pr.Number),
		"autoMergeRequest": autoMerge,
		"author":           map[string]string{"login": pr.Author},
		"headRepository":   map[string]string{"nameWithOwner": pr.HeadRepo},
		"labels":           map[string]any{"nodes": labels},
		"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
			"oid": pr.Head,
			"statusCheckRollup": map[string]any{"contexts": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": false}, "nodes": contexts,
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
