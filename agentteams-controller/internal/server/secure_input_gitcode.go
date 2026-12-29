package server

import "gopkg.in/yaml.v3"

// GitCode has no confirmed official remote MCP endpoint yet. The trusted
// destination is therefore the public GitCode REST API v5, exposed to Workers
// as a read-only Higress REST MCP server. The endpoint is fixed here and never
// supplied by an Agent.
const (
	gitcodeAPIBase = "https://api.gitcode.com/api/v5"
	gitcodeTimeout = 15000
)

type gitcodeArg struct {
	name, typ, desc string
	required        bool
}

// gitcodeReadOnlyTools is the complete allow-list of tools exposed by the
// gitcode secure-input provider. Only read operations are registered; write
// and merge operations are intentionally absent so a Worker cannot call them
// even if it learns their names.
func gitcodeReadOnlyTools() []map[string]any {
	tool := func(name, description, method, path string, args ...gitcodeArg) map[string]any {
		items := []any{}
		for _, a := range args {
			items = append(items, map[string]any{
				"name": a.name, "type": a.typ, "required": a.required, "description": a.desc,
			})
		}
		return map[string]any{
			"name":            name,
			"description":     description,
			"args":            items,
			"requestTemplate": map[string]any{"url": gitcodeAPIBase + path, "method": method},
		}
	}
	owner := gitcodeArg{"owner", "string", "Repository owner (user or organization)", true}
	repo := gitcodeArg{"repo", "string", "Repository name", true}
	number := gitcodeArg{"number", "number", "Issue or pull request number", true}
	state := gitcodeArg{"state", "string", "Item state: open, closed or all", true}
	branch := gitcodeArg{"branch", "string", "Branch name", true}
	path := gitcodeArg{"path", "string", "Repository file path", true}
	ref := gitcodeArg{"ref", "string", "Branch, tag or commit ref", true}
	return []map[string]any{
		tool("get_user", "Get the authenticated GitCode user", "GET", "/user"),
		tool("list_repos", "List repositories the authenticated user can access", "GET", "/user/repos"),
		tool("get_repo", "Get one GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}", owner, repo),
		tool("list_branches", "List branches of a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/branches", owner, repo),
		tool("get_branch", "Get one branch of a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/branches/{{.args.branch}}", owner, repo, branch),
		tool("list_commits", "List commits reachable from a ref", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/commits?sha={{.args.ref}}&per_page=100", owner, repo, ref),
		tool("list_tags", "List tags of a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/tags", owner, repo),
		tool("list_releases", "List releases of a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/releases", owner, repo),
		tool("get_latest_release", "Get the latest release of a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/releases/latest", owner, repo),
		tool("get_file_contents", "Read a file or directory from a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/contents/{{.args.path}}?ref={{.args.ref}}", owner, repo, path, ref),
		tool("list_issues", "List issues of a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/issues?state={{.args.state}}", owner, repo, state),
		tool("get_issue", "Get one GitCode issue", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/issues/{{.args.number}}", owner, repo, number),
		tool("list_issue_comments", "List comments on a GitCode issue", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/issues/{{.args.number}}/comments", owner, repo, number),
		tool("list_pull_requests", "List pull requests of a GitCode repository", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/pulls?state={{.args.state}}", owner, repo, state),
		tool("get_pull_request", "Get one GitCode pull request", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/pulls/{{.args.number}}", owner, repo, number),
		tool("list_pull_request_files", "List files changed in a GitCode pull request", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/pulls/{{.args.number}}/files", owner, repo, number),
		tool("list_pull_request_comments", "List review comments on a GitCode pull request", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/pulls/{{.args.number}}/comments", owner, repo, number),
		tool("list_pull_request_reviews", "List reviews of a GitCode pull request", "GET", "/repos/{{.args.owner}}/{{.args.repo}}/pulls/{{.args.number}}/reviews", owner, repo, number),
	}
}

func gitcodeReadOnlyToolNames() []string {
	tools := gitcodeReadOnlyTools()
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if name, ok := tool["name"].(string); ok && name != "" {
			names = append(names, name)
		}
	}
	return names
}

// gitcodeReadOnlyRawConfig renders the managed REST MCP tool configuration for
// the gitcode provider. compileMCPRest injects the stored bearer token as the
// upstream Authorization header; the Worker never receives the token itself.
func gitcodeReadOnlyRawConfig(name string) string {
	raw, err := yaml.Marshal(map[string]any{
		"server": map[string]any{"name": name, "type": "rest"},
		"tools":  gitcodeReadOnlyTools(),
	})
	if err != nil {
		return ""
	}
	return string(raw)
}
