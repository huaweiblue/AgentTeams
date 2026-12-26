package knowledge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientListAndCreateKnowledgeBase(t *testing.T) {
	t.Helper()
	var gotAuth, gotCreateBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/teams/team-a/knowledge-bases":
			_, _ = io.WriteString(w, `{"data":[{"id":"kb-1","name":"Team KB"},{"id":"kb-2","name":"External","isTeamKnowledgeBase":false}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/teams/team-a/knowledge-bases":
			body, _ := io.ReadAll(r.Body)
			gotCreateBody = string(body)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"data":{"id":"kb-3","name":"New KB","description":"reports"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "provisioner-token")
	kbs, err := client.ListKnowledgeBases(context.Background(), "team-a")
	if err != nil {
		t.Fatalf("ListKnowledgeBases() error = %v", err)
	}
	if len(kbs) != 2 || kbs[1].Name != "External" || kbs[1].IsTeamKnowledgeBase {
		t.Fatalf("knowledge bases = %+v", kbs)
	}
	if gotAuth != "Bearer provisioner-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}

	kb, err := client.CreateKnowledgeBase(context.Background(), "team-a", CreateKnowledgeBaseRequest{Name: "New KB", Description: "reports"})
	if err != nil {
		t.Fatalf("CreateKnowledgeBase() error = %v", err)
	}
	if kb.ID != "kb-3" || kb.Name != "New KB" || kb.Description != "reports" {
		t.Fatalf("created = %+v", kb)
	}
	if !strings.Contains(gotCreateBody, `"name":"New KB"`) {
		t.Fatalf("create body = %s", gotCreateBody)
	}
}

func TestClientUploadKnowledgeDocumentUsesMultipartAndEnvelope(t *testing.T) {
	var gotPath, gotAuth, gotFile, gotFileName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		if file, header, err := r.FormFile("file"); err == nil {
			defer file.Close()
			body, _ := io.ReadAll(file)
			gotFile = string(body)
			gotFileName = header.Filename
		}
		_, _ = io.WriteString(w, `{"success":true,"data":{"knowledgeId":"doc-1","title":"guide.md","fileName":"guide.md","parseStatus":"pending"}}`)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "provisioner-token")
	result, err := client.UploadKnowledgeDocument(context.Background(), "team-a", "kb-1", "guide.md", strings.NewReader("hello knowledge"))
	if err != nil {
		t.Fatalf("UploadKnowledgeDocument() error = %v", err)
	}
	if gotPath != "/v1/teams/team-a/knowledge-bases/kb-1/documents" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer provisioner-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotFile != "hello knowledge" || gotFileName != "guide.md" {
		t.Fatalf("file = %q filename = %q", gotFile, gotFileName)
	}
	if result.KnowledgeID != "doc-1" || result.Title != "guide.md" || result.ParseStatus != "pending" {
		t.Fatalf("result = %+v", result)
	}
}

func TestClientReturnsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"knowledge base already exists"}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "provisioner-token")
	_, err := client.CreateKnowledgeBase(context.Background(), "team-a", CreateKnowledgeBaseRequest{Name: "duplicate"})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *HTTPError", err)
	}
	if httpErr.StatusCode != http.StatusBadRequest || !strings.Contains(httpErr.Body, "already exists") {
		t.Fatalf("http error = %+v", httpErr)
	}
}
