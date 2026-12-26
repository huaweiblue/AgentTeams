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
