package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeKnowledgeBases struct {
	list    []knowledge.KnowledgeBaseSummary
	err     error
	created *knowledge.CreateKnowledgeBaseRequest
	team    string
	kbID    string
	file    string
	body    string
}

func (f *fakeKnowledgeBases) ListKnowledgeBases(_ context.Context, team string) ([]knowledge.KnowledgeBaseSummary, error) {
	f.team = team
	return f.list, f.err
}

func (f *fakeKnowledgeBases) CreateKnowledgeBase(_ context.Context, team string, req knowledge.CreateKnowledgeBaseRequest) (*knowledge.KnowledgeBaseSummary, error) {
	f.team = team
	f.created = &req
	if f.err != nil {
		return nil, f.err
	}
	if f.list != nil {
		return &f.list[0], nil
	}
	return &knowledge.KnowledgeBaseSummary{}, nil
}

func (f *fakeKnowledgeBases) UploadKnowledgeDocument(_ context.Context, team, kbID, filename string, content io.Reader) (*knowledge.UploadKnowledgeDocumentResponse, error) {
	f.team = team
	f.kbID = kbID
	f.file = filename
	data, _ := io.ReadAll(content)
	f.body = string(data)
	if f.err != nil {
		return nil, f.err
	}
	return &knowledge.UploadKnowledgeDocumentResponse{KnowledgeID: "doc-1", Title: filename, FileName: filename, ParseStatus: "pending"}, nil
}

func knowledgeTestHandler(t *testing.T, manager knowledge.KnowledgeBaseManager) *ResourceHandler {
	t.Helper()
	team := &v1beta1.Team{}
	team.Name = "alpha"
	team.Namespace = "default"
	team.Spec.WorkerMembers = []v1beta1.TeamWorkerRef{{Name: "lead", Role: "team_leader"}}
	team.CreationTimestamp = metav1.Now()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(team).Build()
	return NewResourceHandler(k8s, "default", nil, "", nil).WithKnowledgeBases(manager)
}

func knowledgeCaller(team string) context.Context {
	return context.WithValue(context.Background(), authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{
		Role:     authpkg.RoleHuman,
		Username: "alice",
		Team:     team,
	})
}

func TestListTeamKnowledgeBasesAdmin(t *testing.T) {
	manager := &fakeKnowledgeBases{list: []knowledge.KnowledgeBaseSummary{{ID: "kb-1", Name: "Team KB", IsTeamKnowledgeBase: true}, {ID: "kb-2", Name: "External"}}}
	h := knowledgeTestHandler(t, manager)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/teams/alpha/knowledge-bases", nil)
	req.SetPathValue("name", "alpha")
	rec := httptest.NewRecorder()
	h.ListTeamKnowledgeBases(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got TeamKnowledgeBasesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Total != 2 || len(got.KnowledgeBases) != 2 || got.KnowledgeBases[0].ID != "kb-1" || !got.KnowledgeBases[0].IsTeamKnowledgeBase {
		t.Fatalf("unexpected response: %+v", got)
	}
}

func TestTeamKnowledgeBasesRejectOutsiderAndMissingTeam(t *testing.T) {
	h := knowledgeTestHandler(t, &fakeKnowledgeBases{})
	for _, tc := range []struct {
		name   string
		team   string
		status int
	}{
		{"outsider", "beta", http.StatusNotFound},
		{"missing", "missing", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/teams/"+tc.name+"/knowledge-bases", nil)
			req = req.WithContext(knowledgeCaller(tc.team))
			req.SetPathValue("name", tc.team)
			if tc.name == "outsider" {
				req.SetPathValue("name", "alpha")
			}
			rec := httptest.NewRecorder()
			h.ListTeamKnowledgeBases(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
}

func TestCreateTeamKnowledgeBaseValidationAndErrorMapping(t *testing.T) {
	manager := &fakeKnowledgeBases{}
	h := knowledgeTestHandler(t, manager)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams/alpha/knowledge-bases", strings.NewReader(`{"name":"Runbooks","description":"ops"}`))
	req.SetPathValue("name", "alpha")
	rec := httptest.NewRecorder()
	h.CreateTeamKnowledgeBase(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if manager.created == nil || manager.created.Name != "Runbooks" || manager.team != "alpha" {
		t.Fatalf("manager got team=%q req=%+v", manager.team, manager.created)
	}

	manager.err = &knowledge.HTTPError{StatusCode: http.StatusConflict, Body: `{"error":"name already exists"}`}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/teams/alpha/knowledge-bases", strings.NewReader(`{"name":"Runbooks"}`))
	req.SetPathValue("name", "alpha")
	rec = httptest.NewRecorder()
	h.CreateTeamKnowledgeBase(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "name already exists") {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/teams/alpha/knowledge-bases", strings.NewReader(`{"name":"x","unknown":true}`))
	req.SetPathValue("name", "alpha")
	rec = httptest.NewRecorder()
	h.CreateTeamKnowledgeBase(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d", rec.Code)
	}
}

func TestUploadTeamKnowledgeDocument(t *testing.T) {
	manager := &fakeKnowledgeBases{}
	h := knowledgeTestHandler(t, manager)
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	_ = mw.WriteField("fileName", "runbook.md")
	part, err := mw.CreateFormFile("file", "original.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("# Runbook\nsteps"))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams/alpha/knowledge-bases/kb-1/documents", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("name", "alpha")
	req.SetPathValue("kb", "kb-1")
	rec := httptest.NewRecorder()
	h.UploadTeamKnowledgeDocument(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if manager.team != "alpha" || manager.kbID != "kb-1" || manager.file != "runbook.md" || manager.body != "# Runbook\nsteps" {
		t.Fatalf("manager got team=%q kb=%q file=%q body=%q", manager.team, manager.kbID, manager.file, manager.body)
	}

	// Missing file -> 400.
	body = &bytes.Buffer{}
	mw = multipart.NewWriter(body)
	_ = mw.WriteField("fileName", "runbook.md")
	_ = mw.Close()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/teams/alpha/knowledge-bases/kb-1/documents", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("name", "alpha")
	req.SetPathValue("kb", "kb-1")
	rec = httptest.NewRecorder()
	h.UploadTeamKnowledgeDocument(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing file status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestTeamKnowledgeServiceUnavailable(t *testing.T) {
	h := knowledgeTestHandler(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/teams/alpha/knowledge-bases", nil)
	req.SetPathValue("name", "alpha")
	rec := httptest.NewRecorder()
	h.ListTeamKnowledgeBases(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
}
