package server

import (
	"strconv"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func TestValidateMCPAuthorization(t *testing.T) {
	if err := validateMCPAuthorization(nil); err != nil {
		t.Fatalf("nil authz: %v", err)
	}
	for _, pattern := range []string{"*", "jenkins_*", "k8s_get_pod", "a.b:c-d_e", "tool"} {
		authz := &v1beta1.MCPAuthorization{Allow: []string{pattern}, Deny: []string{pattern}}
		if err := validateMCPAuthorization(authz); err != nil {
			t.Errorf("pattern %q rejected: %v", pattern, err)
		}
	}
	bad := map[string]string{
		"":       "empty",
		" ":      "whitespace",
		"x y":    "space",
		"x\ny":   "newline",
		"a*b":    "wildcard inside",
		"*a":     "leading wildcard",
		"a**":    "double wildcard",
		"tool* ": "trailing space",
		"ü":      "non-ASCII",
		"tool/1": "slash",
	}
	for pattern, why := range bad {
		for _, list := range []string{"allow", "deny"} {
			authz := &v1beta1.MCPAuthorization{Allow: []string{"*"}}
			if list == "allow" {
				authz.Allow = []string{pattern}
			} else {
				authz.Deny = []string{pattern}
			}
			err := validateMCPAuthorization(authz)
			if err == nil || !strings.Contains(err.Error(), "authz "+list) || !strings.Contains(err.Error(), strconv.Quote(pattern)) {
				t.Errorf("%s pattern %q in %s: error = %v, want a %s error naming the pattern", why, pattern, list, err, list)
			}
		}
	}
	for _, list := range []string{"allow", "deny"} {
		authz := &v1beta1.MCPAuthorization{Allow: []string{"a", "b", "a"}}
		if list == "deny" {
			authz.Allow, authz.Deny = nil, []string{"a", "b", "a"}
		}
		if err := validateMCPAuthorization(authz); err == nil || !strings.Contains(err.Error(), "repeats") || !strings.Contains(err.Error(), `"a"`) {
			t.Errorf("duplicate in %s: error = %v, want a duplicate error", list, err)
		}
	}
}

func TestValidateMCPApprovalsRejectsRuntimeHeaders(t *testing.T) {
	err := validateMCPApprovals([]v1beta1.MCPServer{{
		Name:    "weknora",
		URL:     "http://weknora/mcp/endpoint",
		Headers: map[string]string{"Authorization": "Bearer secret"},
	}})
	if err == nil || !strings.Contains(err.Error(), "weknora") || !strings.Contains(err.Error(), "runtime-only") {
		t.Fatalf("error = %v, want a runtime-only header rejection naming the server", err)
	}
	if err := validateMCPApprovals([]v1beta1.MCPServer{{Name: "plain", URL: "http://gw/mcp"}}); err != nil {
		t.Fatalf("plain server: %v", err)
	}
}

func TestValidateKnowledgeBaseIDs(t *testing.T) {
	valid := []string{"8297b145-2b03-4b4b-86a5-a0480f90bb9c", "KB_1.2:prod"}
	if err := validateKnowledgeBaseIDs(valid); err != nil {
		t.Fatalf("valid ids: %v", err)
	}
	for _, id := range []string{"", "has space", "a/b", "x\ny", strings.Repeat("a", 129)} {
		if err := validateKnowledgeBaseIDs([]string{id}); err == nil {
			t.Errorf("id %q was accepted", id)
		}
	}
	tooMany := make([]string, maxKnowledgeBaseIDs+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i)
	}
	if err := validateKnowledgeBaseIDs(tooMany); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("too many ids: error = %v", err)
	}
}

func TestNormalizeKnowledgeBaseIDs(t *testing.T) {
	got := normalizeKnowledgeBaseIDs([]string{" a ", "", "b", "a", "c\t"})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	if normalizeKnowledgeBaseIDs(nil) != nil {
		t.Fatal("nil input should stay nil")
	}
}

func TestValidateMCPServersAuthz(t *testing.T) {
	if err := validateMCPServersAuthz([]v1beta1.MCPServer{
		{Name: "plain", URL: "http://gw/mcp"},
		{Name: "ops", URL: "http://gw/mcp", Authz: &v1beta1.MCPAuthorization{Allow: []string{"k8s_*"}, Deny: []string{"*"}}},
	}); err != nil {
		t.Fatalf("valid servers: %v", err)
	}
	err := validateMCPServersAuthz([]v1beta1.MCPServer{{Name: "ops", Authz: &v1beta1.MCPAuthorization{Deny: []string{"a*b"}}}})
	if err == nil || !strings.Contains(err.Error(), "MCP ops") || !strings.Contains(err.Error(), `authz deny pattern "a*b"`) {
		t.Fatalf("error = %v, want it to name the server and the pattern", err)
	}
}
