package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// MCPAuthzPolicyVersion is the schema version of the policy file.
const MCPAuthzPolicyVersion = 1

// MCPAuthzPolicyKey is the Secret data key that holds the policy file.
const MCPAuthzPolicyKey = "policy.json"

// MCPAuthzSecretPrefix starts the name of every policy Secret; the service follows it.
const MCPAuthzSecretPrefix = "mcp-authz-"

// DefaultMCPAuthzInterval is the delay between two syncs when none is configured,
// and no configured delay below MinMCPAuthzInterval is applied.
const (
	DefaultMCPAuthzInterval = 60 * time.Second
	MinMCPAuthzInterval     = 5 * time.Second
)

const (
	mcpAuthzLabelManagedBy = "app.kubernetes.io/managed-by"
	mcpAuthzLabelService   = "agentteams.io/mcp-authz-service"
)

// MCPAuthzTarget names an MCP service and the namespace that receives its policy Secret.
type MCPAuthzTarget struct {
	Service   string
	Namespace string
}

func (t MCPAuthzTarget) String() string { return t.Namespace + "/" + t.Service }

// ParseMCPAuthzTargets parses the comma-separated "service=namespace" pairs of
// AGENTTEAMS_MCP_AUTHZ_TARGETS. Empty input yields no targets. A malformed item
// fails the parse and is named in the error; both names must be DNS-1123 labels
// because they become Secret and namespace names.
func ParseMCPAuthzTargets(raw string) ([]MCPAuthzTarget, error) {
	var targets []MCPAuthzTarget
	seen := make(map[MCPAuthzTarget]struct{})
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		service, namespace, found := strings.Cut(item, "=")
		target := MCPAuthzTarget{Service: strings.TrimSpace(service), Namespace: strings.TrimSpace(namespace)}
		if !found || !validMCPAuthzName(target.Service) || !validMCPAuthzName(target.Namespace) {
			return nil, fmt.Errorf("invalid MCP authz target %q: expected service=namespace with DNS-1123 label names", item)
		}
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
	}
	return targets, nil
}

// validMCPAuthzName reports whether name is usable as a Secret name part or namespace.
func validMCPAuthzName(name string) bool {
	return len(validation.IsDNS1123Label(name)) == 0
}

// MCPAuthServiceFromURL derives the MCP service name from a server URL: the
// first path segment after "/mcp-servers/", or else the first DNS label of the
// host. It returns "" when the URL does not parse or names neither.
func MCPAuthServiceFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if _, rest, found := strings.Cut(u.Path, "/mcp-servers/"); found {
		if segment, _, _ := strings.Cut(rest, "/"); segment != "" {
			return segment
		}
	}
	host := u.Hostname()
	if host == "" {
		return ""
	}
	label, _, _ := strings.Cut(host, ".")
	return label
}

// MCPAuthzPolicy is the content of one service's policy.json. The JSON field
// order is part of the format the MCP servers read.
type MCPAuthzPolicy struct {
	Version     int             `json:"version"`
	Service     string          `json:"service"`
	GeneratedAt string          `json:"generatedAt"`
	Agents      []MCPAuthzAgent `json:"agents"`
}

// MCPAuthzAgent is one agent's tool patterns for one MCP service.
type MCPAuthzAgent struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Consumer string   `json:"consumer"`
	Allow    []string `json:"allow"`
	Deny     []string `json:"deny,omitempty"`
}

// mcpAuthzEntry is one MCP server entry of an agent, resolved to its service.
type mcpAuthzEntry struct {
	service string
	agent   MCPAuthzAgent
}

// mcpAuthzEntries lists the Worker and Manager MCP entries whose URL names a
// service, in resource order. An entry without authz, or with an empty allow,
// allows every tool.
func mcpAuthzEntries(workers []v1beta1.Worker, managers []v1beta1.Manager) []mcpAuthzEntry {
	var entries []mcpAuthzEntry
	appendServers := func(name, kind, consumer string, servers []v1beta1.MCPServer) {
		for _, server := range servers {
			service := MCPAuthServiceFromURL(server.URL)
			if service == "" {
				continue
			}
			agent := MCPAuthzAgent{Name: name, Kind: kind, Consumer: consumer, Allow: []string{"*"}}
			if server.Authz != nil {
				if len(server.Authz.Allow) > 0 {
					agent.Allow = slices.Clone(server.Authz.Allow)
				}
				if len(server.Authz.Deny) > 0 {
					agent.Deny = slices.Clone(server.Authz.Deny)
				}
			}
			entries = append(entries, mcpAuthzEntry{service: service, agent: agent})
		}
	}
	for i := range workers {
		worker := &workers[i]
		appendServers(worker.Name, "Worker", "worker-"+worker.Spec.EffectiveWorkerName(worker.Name), worker.Spec.McpServers)
	}
	for i := range managers {
		manager := &managers[i]
		appendServers(manager.Name, "Manager", "manager", manager.Spec.McpServers)
	}
	return entries
}

// BuildMCPAuthzPolicies aggregates the Worker and Manager MCP entries into one
// policy per target. Only services with a target are included, and every target
// gets a policy even when no agent uses its service. Agents are sorted by kind
// and name, and generatedAt is UTC with second precision, so the output only
// changes when the inputs do.
func BuildMCPAuthzPolicies(workers []v1beta1.Worker, managers []v1beta1.Manager, targets []MCPAuthzTarget, now time.Time) map[MCPAuthzTarget]*MCPAuthzPolicy {
	generatedAt := now.UTC().Truncate(time.Second).Format(time.RFC3339)
	policies := make(map[MCPAuthzTarget]*MCPAuthzPolicy, len(targets))
	for _, target := range targets {
		policies[target] = &MCPAuthzPolicy{Version: MCPAuthzPolicyVersion, Service: target.Service, GeneratedAt: generatedAt, Agents: []MCPAuthzAgent{}}
	}
	for _, entry := range mcpAuthzEntries(workers, managers) {
		for target, policy := range policies {
			if target.Service == entry.service {
				policy.Agents = appendMCPAuthzAgent(policy.Agents, entry.agent)
			}
		}
	}
	for _, policy := range policies {
		sort.Slice(policy.Agents, func(i, j int) bool {
			a, b := policy.Agents[i], policy.Agents[j]
			if a.Kind != b.Kind {
				return a.Kind < b.Kind
			}
			return a.Name < b.Name
		})
	}
	return policies
}

// appendMCPAuthzAgent merges agent into agents. An agent bound to one service
// more than once keeps a single entry holding the union of its patterns.
func appendMCPAuthzAgent(agents []MCPAuthzAgent, agent MCPAuthzAgent) []MCPAuthzAgent {
	for i := range agents {
		if agents[i].Kind == agent.Kind && agents[i].Name == agent.Name {
			agents[i].Allow = unionMCPAuthzPatterns(agents[i].Allow, agent.Allow)
			agents[i].Deny = unionMCPAuthzPatterns(agents[i].Deny, agent.Deny)
			return agents
		}
	}
	return append(agents, agent)
}

// unionMCPAuthzPatterns joins two pattern lists in first-seen order; a list
// that is only "*" stands for every tool and absorbs the other list.
func unionMCPAuthzPatterns(a, b []string) []string {
	if slices.Equal(a, []string{"*"}) {
		return a
	}
	if slices.Equal(b, []string{"*"}) {
		return b
	}
	for _, pattern := range b {
		if !slices.Contains(a, pattern) {
			a = append(a, pattern)
		}
	}
	return a
}

// MCPAuthzSyncer writes every target's policy into its namespace. Build it with
// a struct literal: Reader lists the Worker and Manager resources and accepts a
// controller-runtime fake client, while Secrets writes the policy Secrets and
// accepts a client-go fake clientset. Interval, Log and Now fall back to
// defaults when left unset.
type MCPAuthzSyncer struct {
	Reader    crclient.Reader
	Secrets   kubernetes.Interface
	Namespace string
	Targets   []MCPAuthzTarget
	Interval  time.Duration
	Log       logr.Logger
	Now       func() time.Time
}

// Run syncs once and then every Interval until ctx is done. Sync errors are
// logged and never end the loop.
func (s *MCPAuthzSyncer) Run(ctx context.Context) {
	s.syncAndLog(ctx)
	ticker := time.NewTicker(s.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.syncAndLog(ctx)
		}
	}
}

// Sync rewrites every target's Secret from the current Worker and Manager
// resources. A missing Secret is created and an existing one is updated only
// when its content differs; nothing is deleted. A failed target does not stop
// the other targets, and the errors are joined. Services that no target covers
// are logged and skipped.
func (s *MCPAuthzSyncer) Sync(ctx context.Context) error {
	var workers v1beta1.WorkerList
	if err := s.Reader.List(ctx, &workers, crclient.InNamespace(s.Namespace)); err != nil {
		return fmt.Errorf("list Workers: %w", err)
	}
	var managers v1beta1.ManagerList
	if err := s.Reader.List(ctx, &managers, crclient.InNamespace(s.Namespace)); err != nil {
		return fmt.Errorf("list Managers: %w", err)
	}
	policies := BuildMCPAuthzPolicies(workers.Items, managers.Items, s.Targets, s.now())
	s.logUncovered(mcpAuthzEntries(workers.Items, managers.Items), policies)

	targets := make([]MCPAuthzTarget, 0, len(policies))
	for target := range policies {
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Namespace != targets[j].Namespace {
			return targets[i].Namespace < targets[j].Namespace
		}
		return targets[i].Service < targets[j].Service
	})
	var errs []error
	for _, target := range targets {
		if err := s.ensureSecret(ctx, target, policies[target]); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", target, err))
		}
	}
	return errors.Join(errs...)
}

func (s *MCPAuthzSyncer) syncAndLog(ctx context.Context) {
	if err := s.Sync(ctx); err != nil {
		s.log().Error(err, "MCP authz policy sync failed")
	}
}

// ensureSecret writes policy to the mcp-authz-<service> Secret of target's namespace.
func (s *MCPAuthzSyncer) ensureSecret(ctx context.Context, target MCPAuthzTarget, policy *MCPAuthzPolicy) error {
	data, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("marshal policy: %w", err)
	}
	name := MCPAuthzSecretPrefix + target.Service
	labels := map[string]string{mcpAuthzLabelManagedBy: "agentteams-controller", mcpAuthzLabelService: target.Service}
	secrets := s.Secrets.CoreV1().Secrets(target.Namespace)
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		created := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: target.Namespace, Labels: labels},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{MCPAuthzPolicyKey: data},
		}
		_, err = secrets.Create(ctx, created, metav1.CreateOptions{})
		if err == nil {
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create Secret: %w", err)
		}
		// Another replica created the Secret first: align its content instead.
		existing, err = secrets.Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return fmt.Errorf("get Secret: %w", err)
	}
	if sameMCPAuthzContent(existing.Data[MCPAuthzPolicyKey], policy) && hasLabels(existing.Labels, labels) {
		return nil
	}
	if existing.Data == nil {
		existing.Data = make(map[string][]byte, 1)
	}
	existing.Data[MCPAuthzPolicyKey] = data
	if existing.Labels == nil {
		existing.Labels = make(map[string]string, len(labels))
	}
	for key, value := range labels {
		existing.Labels[key] = value
	}
	if _, err := secrets.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update Secret: %w", err)
	}
	return nil
}

// sameMCPAuthzContent reports whether the stored policy.json already holds the
// policy's version, service and agents. generatedAt is left out so that a
// policy whose inputs did not change is not rewritten on every sync; the stored
// value stays the time of the last change.
func sameMCPAuthzContent(stored []byte, policy *MCPAuthzPolicy) bool {
	var current MCPAuthzPolicy
	if err := json.Unmarshal(stored, &current); err != nil {
		return false
	}
	if current.Version != policy.Version || current.Service != policy.Service || len(current.Agents) != len(policy.Agents) {
		return false
	}
	for i, agent := range policy.Agents {
		stored := current.Agents[i]
		if agent.Name != stored.Name || agent.Kind != stored.Kind || agent.Consumer != stored.Consumer ||
			!slices.Equal(agent.Allow, stored.Allow) || !slices.Equal(agent.Deny, stored.Deny) {
			return false
		}
	}
	return true
}

// logUncovered reports the services that agents reference but no target covers.
func (s *MCPAuthzSyncer) logUncovered(entries []mcpAuthzEntry, policies map[MCPAuthzTarget]*MCPAuthzPolicy) {
	covered := make(map[string]bool, len(policies))
	for target := range policies {
		covered[target.Service] = true
	}
	var uncovered []string
	for _, entry := range entries {
		if !covered[entry.service] {
			uncovered = append(uncovered, entry.service)
		}
	}
	if len(uncovered) == 0 {
		return
	}
	slices.Sort(uncovered)
	s.log().Info("MCP services without an authz target are not synced", "services", slices.Compact(uncovered))
}

// hasLabels reports whether current carries every expected label value.
func hasLabels(current, expected map[string]string) bool {
	for key, value := range expected {
		if current[key] != value {
			return false
		}
	}
	return true
}

func (s *MCPAuthzSyncer) interval() time.Duration {
	switch {
	case s.Interval <= 0:
		return DefaultMCPAuthzInterval
	case s.Interval < MinMCPAuthzInterval:
		return MinMCPAuthzInterval
	default:
		return s.Interval
	}
}

func (s *MCPAuthzSyncer) log() logr.Logger {
	if s.Log.GetSink() == nil {
		return logr.Discard()
	}
	return s.Log
}

func (s *MCPAuthzSyncer) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}
