package apiserver

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestPackagedAgentApprovalSchemas(t *testing.T) {
	for _, dir := range []string{"../../config/crd", "../../../helm/agentteams/crds"} {
		for _, resource := range []string{"workers", "managers"} {
			name := filepath.Join(dir, resource+".agentteams.io.yaml")
			t.Run(name, func(t *testing.T) {
				data, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				var crd apiextensionsv1.CustomResourceDefinition
				if err := yaml.UnmarshalStrict(data, &crd); err != nil {
					t.Fatal(err)
				}
				for _, version := range crd.Spec.Versions {
					if version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
						t.Fatal("missing resource schema")
					}
					fields := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties
					approval := fields["approvalMode"]
					if approval.Type != "string" || len(approval.Enum) != 2 ||
						string(approval.Enum[0].Raw) != `"ask"` || string(approval.Enum[1].Raw) != `"allow"` {
						t.Fatalf("invalid approvalMode schema: %+v", approval)
					}
					if fields["mcpServers"].Type != "array" {
						t.Fatal("MCP assignments must remain a spec field")
					}
				}
			})
		}
	}
}

func TestPackagedMCPAuthorizationSchemas(t *testing.T) {
	for _, dir := range []string{"../../config/crd", "../../../helm/agentteams/crds"} {
		for _, resource := range []string{"workers", "managers"} {
			name := filepath.Join(dir, resource+".agentteams.io.yaml")
			t.Run(name, func(t *testing.T) {
				data, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				var crd apiextensionsv1.CustomResourceDefinition
				if err := yaml.UnmarshalStrict(data, &crd); err != nil {
					t.Fatal(err)
				}
				for _, version := range crd.Spec.Versions {
					fields := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties
					authz := fields["mcpServers"].Items.Schema.Properties["authz"]
					if authz.Type != "object" {
						t.Fatalf("mcpServers items must offer an authz object: %+v", authz)
					}
					for _, list := range []string{"allow", "deny"} {
						schema := authz.Properties[list]
						if schema.Type != "array" || schema.Items.Schema.Type != "string" || schema.Items.Schema.MinLength == nil || *schema.Items.Schema.MinLength != 1 {
							t.Fatalf("invalid authz.%s schema: %+v", list, schema)
						}
						pattern := regexp.MustCompile(schema.Items.Schema.Pattern)
						for _, accepted := range []string{"*", "jenkins_*", "k8s_get_pod"} {
							if !pattern.MatchString(accepted) {
								t.Errorf("authz.%s pattern rejects %q", list, accepted)
							}
						}
						for _, rejected := range []string{"a*b", "", "x y"} {
							if pattern.MatchString(rejected) {
								t.Errorf("authz.%s pattern accepts %q", list, rejected)
							}
						}
					}
				}
			})
		}
	}
}
