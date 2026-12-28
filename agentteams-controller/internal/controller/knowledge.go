package controller

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	knowledgeSecretPrefix           = "knowledge-"
	knowledgeSecretToken            = "token"
	knowledgeSecretEndpointID       = "endpoint-id"
	knowledgeSecretMCPURL           = "mcp-url"
	knowledgeSecretWriterToken      = "writer-token"
	knowledgeSecretWriterEndpointID = "writer-endpoint-id"
	knowledgeSecretWriterMCPURL     = "writer-mcp-url"
	knowledgeSecretTenantID         = "tenant-id"
	knowledgeSecretTeam             = "team"
	knowledgeSecretWorker           = "worker"
)

// knowledgeSecretName derives a deterministic, DNS-safe Secret name for a
// Worker. Worker names may be up to 63 characters, so long names are shortened
// with an FNV-1a suffix.
func knowledgeSecretName(workerName string) string {
	name := knowledgeSecretPrefix + workerName
	if len(name) <= 63 {
		return name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(workerName))
	suffix := fmt.Sprintf("-%08x", h.Sum32())
	max := 63 - len(knowledgeSecretPrefix) - len(suffix)
	if max < 0 {
		max = 0
	}
	return knowledgeSecretPrefix + strings.TrimRight(workerName[:max], "-.") + suffix
}

// reconcileWorkerKnowledge ensures the worker's WeKnora read MCP endpoint and,
// when allowWriter is true (team leader with curation enabled), its separate
// curation endpoint. Tokens are stored in one controller-owned Secret and only
// projected into runtime configuration.
func reconcileWorkerKnowledge(
	ctx context.Context,
	c client.Client,
	prov knowledge.Provisioner,
	w *v1beta1.Worker,
	teamName string,
	allowWriter bool,
) ([]*v1beta1.MCPServer, error) {
	if prov == nil || strings.TrimSpace(teamName) == "" {
		return nil, nil
	}
	secretName := knowledgeSecretName(w.Name)

	existingSecret := &corev1.Secret{}
	data := map[string][]byte{}
	var existingToken, existingEndpointID, existingWriterToken, existingWriterEndpointID, currentTeam string
	err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: secretName}, existingSecret)
	switch {
	case err == nil:
		for key, value := range existingSecret.Data {
			data[key] = append([]byte(nil), value...)
		}
		existingToken = string(existingSecret.Data[knowledgeSecretToken])
		existingEndpointID = string(existingSecret.Data[knowledgeSecretEndpointID])
		existingWriterToken = string(existingSecret.Data[knowledgeSecretWriterToken])
		existingWriterEndpointID = string(existingSecret.Data[knowledgeSecretWriterEndpointID])
		currentTeam = string(existingSecret.Data[knowledgeSecretTeam])
	case apierrors.IsNotFound(err):
	default:
		return nil, fmt.Errorf("get knowledge secret %s: %w", secretName, err)
	}

	prev := w.Status.Knowledge
	if prev != nil {
		if currentTeam == "" {
			currentTeam = prev.Team
		}
	}
	// Moving a Worker directly between teams must revoke the endpoints in the
	// old tenant before creating the binding in the new tenant. The same name
	// could otherwise leave an accessible token behind in the old team.
	if currentTeam != "" && currentTeam != teamName {
		if err := cleanupWorkerKnowledge(ctx, c, prov, w); err != nil {
			setKnowledgeNotReady(w, teamName, secretName, err)
			return nil, err
		}
		existingToken = ""
		existingEndpointID = ""
		existingWriterToken = ""
		existingWriterEndpointID = ""
		data = map[string][]byte{}
		prev = nil
	}

	req := knowledge.EnsureAgentRequest{
		Team:             teamName,
		Worker:           w.Name,
		KnowledgeBaseIDs: append([]string(nil), w.Spec.KnowledgeBaseIDs...),
	}
	if prev != nil && prev.EndpointID != "" {
		req.EndpointID = prev.EndpointID
	}
	if req.EndpointID == "" {
		req.EndpointID = existingEndpointID
	}
	// A missing token means the previous Secret was lost or never written;
	// rotate so the controller can obtain a usable token exactly once.
	if existingToken == "" {
		req.RotateToken = true
	}

	resp, err := prov.EnsureAgent(ctx, req)
	if err != nil {
		setKnowledgeNotReady(w, teamName, secretName, err)
		return nil, err
	}
	token := resp.Token
	if token == "" {
		token = existingToken
	}
	if token == "" {
		err := errors.New("knowledge provisioner returned no endpoint token")
		setKnowledgeNotReady(w, teamName, secretName, err)
		return nil, err
	}

	data[knowledgeSecretToken] = []byte(token)
	data[knowledgeSecretEndpointID] = []byte(resp.EndpointID)
	data[knowledgeSecretMCPURL] = []byte(resp.MCPURL)
	data[knowledgeSecretTenantID] = []byte(fmt.Sprintf("%d", resp.TenantID))
	data[knowledgeSecretTeam] = []byte(teamName)
	data[knowledgeSecretWorker] = []byte(w.Name)

	servers := make([]*v1beta1.MCPServer, 0, 2)
	servers = append(servers, &v1beta1.MCPServer{
		Name:      knowledge.MCPServerName,
		URL:       resp.MCPURL,
		Transport: "http",
		Headers:   map[string]string{"Authorization": "Bearer " + token},
	})

	ks := &v1beta1.KnowledgeStatus{}
	if prev != nil {
		*ks = *prev
	}
	ks.Team = teamName
	ks.TenantID = resp.TenantID
	ks.TenantName = resp.TenantName
	ks.KnowledgeBaseID = resp.KnowledgeBaseID
	ks.KnowledgeBaseName = resp.KnowledgeBaseName
	ks.EndpointID = resp.EndpointID
	ks.EndpointName = resp.EndpointName
	ks.MCPURL = resp.MCPURL
	ks.SecretName = secretName
	ks.Ready = true
	ks.Message = ""
	if prev != nil {
		if ks.TenantName == "" {
			ks.TenantName = prev.TenantName
		}
		if ks.KnowledgeBaseName == "" {
			ks.KnowledgeBaseName = prev.KnowledgeBaseName
		}
	}

	var writerErr error
	if allowWriter {
		writerReq := knowledge.EnsureAgentRequest{
			Team:   teamName,
			Worker: w.Name,
			Writer: true,
		}
		if prev != nil && prev.WriterEndpointID != "" {
			writerReq.EndpointID = prev.WriterEndpointID
		}
		if writerReq.EndpointID == "" {
			writerReq.EndpointID = existingWriterEndpointID
		}
		if existingWriterToken == "" {
			writerReq.RotateToken = true
		}
		writerResp, err := prov.EnsureAgent(ctx, writerReq)
		if err != nil {
			writerErr = err
			ks.WriterReady = false
			ks.WriterMessage = truncateKnowledgeMessage(err)
			if ks.WriterEndpointID == "" {
				ks.WriterEndpointID = existingWriterEndpointID
			}
			if ks.WriterMCPURL == "" {
				ks.WriterMCPURL = string(existingSecret.Data[knowledgeSecretWriterMCPURL])
			}
		} else {
			writerToken := writerResp.Token
			if writerToken == "" {
				writerToken = existingWriterToken
			}
			if writerToken == "" {
				writerErr = errors.New("knowledge provisioner returned no writer endpoint token")
				ks.WriterReady = false
				ks.WriterMessage = writerErr.Error()
			} else {
				data[knowledgeSecretWriterToken] = []byte(writerToken)
				data[knowledgeSecretWriterEndpointID] = []byte(writerResp.EndpointID)
				data[knowledgeSecretWriterMCPURL] = []byte(writerResp.MCPURL)
				ks.WriterEndpointID = writerResp.EndpointID
				ks.WriterEndpointName = writerResp.EndpointName
				ks.WriterMCPURL = writerResp.MCPURL
				ks.WriterReady = true
				ks.WriterMessage = ""
				servers = append(servers, &v1beta1.MCPServer{
					Name:      knowledge.MCPServerWriterName,
					URL:       writerResp.MCPURL,
					Transport: "http",
					Headers:   map[string]string{"Authorization": "Bearer " + writerToken},
				})
			}
		}
	} else {
		hasWriter := existingWriterToken != "" || existingWriterEndpointID != "" ||
			(prev != nil && (prev.WriterEndpointID != "" || prev.WriterMCPURL != "" || prev.WriterReady))
		if hasWriter {
			if err := prov.RevokeAgentWriter(ctx, teamName, w.Name, existingWriterEndpointID); err != nil {
				writerErr = err
				ks.WriterReady = false
				ks.WriterMessage = truncateKnowledgeMessage(err)
				if ks.WriterEndpointID == "" {
					ks.WriterEndpointID = existingWriterEndpointID
				}
				if ks.WriterMCPURL == "" {
					ks.WriterMCPURL = string(existingSecret.Data[knowledgeSecretWriterMCPURL])
				}
			} else {
				delete(data, knowledgeSecretWriterToken)
				delete(data, knowledgeSecretWriterEndpointID)
				delete(data, knowledgeSecretWriterMCPURL)
				ks.WriterEndpointID = ""
				ks.WriterEndpointName = ""
				ks.WriterMCPURL = ""
				ks.WriterReady = false
				ks.WriterMessage = ""
			}
		}
	}

	if err := upsertKnowledgeSecret(ctx, c, w, secretName, data); err != nil {
		setKnowledgeNotReady(w, teamName, secretName, err)
		return servers, err
	}
	w.Status.Knowledge = ks
	return servers, writerErr
}

func setKnowledgeNotReady(w *v1beta1.Worker, teamName, secretName string, cause error) {
	ks := &v1beta1.KnowledgeStatus{}
	if w.Status.Knowledge != nil {
		*ks = *w.Status.Knowledge
	}
	ks.Team = teamName
	ks.SecretName = secretName
	ks.Ready = false
	msg := truncateKnowledgeMessage(cause)
	ks.Message = msg
	w.Status.Knowledge = ks
}

func upsertKnowledgeSecret(
	ctx context.Context,
	c client.Client,
	owner *v1beta1.Worker,
	name string,
	data map[string][]byte,
) error {
	secret := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: name}, secret)
	if apierrors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: owner.Namespace, Name: name},
			Type:       corev1.SecretTypeOpaque,
			Data:       data,
		}
		if err := controllerutil.SetControllerReference(owner, secret, c.Scheme()); err != nil {
			return fmt.Errorf("own knowledge secret %s: %w", name, err)
		}
		if err := c.Create(ctx, secret); err != nil {
			return fmt.Errorf("create knowledge secret %s: %w", name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get knowledge secret %s: %w", name, err)
	}
	if !metav1.IsControlledBy(secret, owner) {
		return fmt.Errorf("secret %s already exists and is not controlled by worker %s", name, owner.Name)
	}
	secret.Data = data
	if err := c.Update(ctx, secret); err != nil {
		return fmt.Errorf("update knowledge secret %s: %w", name, err)
	}
	return nil
}

// cleanupWorkerKnowledge revokes the Worker's WeKnora MCP endpoint and removes
// the controller-owned bearer token when the Worker leaves its Team or is
// deleted. The team tenant and knowledge base are retained.
func cleanupWorkerKnowledge(
	ctx context.Context,
	c client.Client,
	prov knowledge.Provisioner,
	w *v1beta1.Worker,
) error {
	secretName := knowledgeSecretName(w.Name)
	teamName := ""
	endpointID := ""
	if w.Status.Knowledge != nil {
		teamName = w.Status.Knowledge.Team
		endpointID = w.Status.Knowledge.EndpointID
	}
	secret := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: secretName}, secret)
	switch {
	case err == nil:
		if teamName == "" {
			teamName = string(secret.Data[knowledgeSecretTeam])
		}
		if endpointID == "" {
			endpointID = string(secret.Data[knowledgeSecretEndpointID])
		}
	case apierrors.IsNotFound(err):
	default:
		return fmt.Errorf("get knowledge secret %s: %w", secretName, err)
	}
	if prov != nil && teamName != "" {
		if err := prov.RevokeAgent(ctx, teamName, w.Name, endpointID); err != nil {
			return fmt.Errorf("revoke worker knowledge endpoint: %w", err)
		}
	}
	if err == nil {
		if err := c.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete knowledge secret %s: %w", secretName, err)
		}
	}
	w.Status.Knowledge = nil
	return nil
}

// knowledgeMCPServerForWorker builds the runtime-only MCP server entry for a
// Worker from its status and controller-owned Secret. It returns (nil, nil)
// until the Worker's knowledge binding is ready.
func knowledgeMCPServerForWorker(
	ctx context.Context,
	c client.Client,
	w *v1beta1.Worker,
) (*v1beta1.MCPServer, error) {
	ks := w.Status.Knowledge
	if ks == nil || !ks.Ready || ks.SecretName == "" {
		return nil, nil
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: ks.SecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get knowledge secret %s for worker %s: %w", ks.SecretName, w.Name, err)
	}
	token := string(secret.Data[knowledgeSecretToken])
	url := ks.MCPURL
	if url == "" {
		url = string(secret.Data[knowledgeSecretMCPURL])
	}
	if token == "" || url == "" {
		return nil, nil
	}
	return &v1beta1.MCPServer{
		Name:      knowledge.MCPServerName,
		URL:       url,
		Transport: "http",
		Headers:   map[string]string{"Authorization": "Bearer " + token},
	}, nil
}

func knowledgeWriterMCPServerForWorker(
	ctx context.Context,
	c client.Client,
	w *v1beta1.Worker,
) (*v1beta1.MCPServer, error) {
	ks := w.Status.Knowledge
	if ks == nil || !ks.WriterReady || ks.SecretName == "" {
		return nil, nil
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: ks.SecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get knowledge secret %s for worker %s: %w", ks.SecretName, w.Name, err)
	}
	token := string(secret.Data[knowledgeSecretWriterToken])
	url := ks.WriterMCPURL
	if url == "" {
		url = string(secret.Data[knowledgeSecretWriterMCPURL])
	}
	if token == "" || url == "" {
		return nil, nil
	}
	return &v1beta1.MCPServer{
		Name:      knowledge.MCPServerWriterName,
		URL:       url,
		Transport: "http",
		Headers:   map[string]string{"Authorization": "Bearer " + token},
	}, nil
}

func truncateKnowledgeMessage(err error) string {
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 512 {
		msg = msg[:512]
	}
	return msg
}

func knowledgeStatusChanged(oldStatus, newStatus *v1beta1.KnowledgeStatus) bool {
	if oldStatus == nil || newStatus == nil {
		return oldStatus != newStatus
	}
	return *oldStatus != *newStatus
}

// withKnowledgeMCPServer returns a copy of spec whose runtime MCP list
// contains the managed WeKnora server. The controller never persists this
// copy with the resolved bearer token.
func withKnowledgeMCPServer(spec v1beta1.WorkerSpec, server *v1beta1.MCPServer) v1beta1.WorkerSpec {
	if server == nil {
		return spec
	}
	out := spec
	servers := make([]v1beta1.MCPServer, 0, len(spec.McpServers)+1)
	for _, s := range spec.McpServers {
		if s.Name == server.Name {
			continue
		}
		servers = append(servers, s)
	}
	servers = append(servers, *server)
	out.McpServers = servers
	return out
}
