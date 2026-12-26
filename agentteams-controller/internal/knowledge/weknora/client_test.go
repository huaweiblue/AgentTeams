package weknora

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListKnowledgeBasesUsesAPIKeyAndDecodesEnvelope(t *testing.T) {
	t.Helper()
	var gotPath, gotKey, gotTenant string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-API-Key")
		gotTenant = r.Header.Get("X-Tenant-ID")
		_, _ = io.WriteString(w, `{"success":true,"data":[{"id":"kb-1","name":"Team KB","description":"team"}]}`)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "platform-key")
	kbs, err := client.ListKnowledgeBases(context.Background(), 42)
	if err != nil {
		t.Fatalf("ListKnowledgeBases() error = %v", err)
	}
	if gotPath != "/api/v1/knowledge-bases" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotKey != "platform-key" {
		t.Fatalf("X-API-Key = %q", gotKey)
	}
	if gotTenant != "42" {
		t.Fatalf("X-Tenant-ID = %q", gotTenant)
	}
	if len(kbs) != 1 || kbs[0].ID != "kb-1" || kbs[0].Name != "Team KB" {
		t.Fatalf("knowledge bases = %+v", kbs)
	}
}

func TestCreateKnowledgeFromFileSendsMultipart(t *testing.T) {
	t.Helper()
	var gotPath, gotKey, gotTenant string
	var gotFile, gotFileName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-API-Key")
		gotTenant = r.Header.Get("X-Tenant-ID")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("ParseMultipartForm() error = %v", err)
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		if file, header, err := r.FormFile("file"); err == nil {
			defer file.Close()
			body, _ := io.ReadAll(file)
			gotFile = string(body)
			gotFileName = header.Filename
		}
		_, _ = io.WriteString(w, `{"success":true,"data":{"id":"doc-1","title":"guide.md","parse_status":"pending"}}`)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "platform-key")
	uploaded, err := client.CreateKnowledgeFromFile(context.Background(), 7, "kb 1", "guide.md", strings.NewReader("hello knowledge"))
	if err != nil {
		t.Fatalf("CreateKnowledgeFromFile() error = %v", err)
	}
	if gotPath != "/api/v1/knowledge-bases/kb%201/knowledge/file" && gotPath != "/api/v1/knowledge-bases/kb 1/knowledge/file" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotKey != "platform-key" || gotTenant != "7" {
		t.Fatalf("headers: key=%q tenant=%q", gotKey, gotTenant)
	}
	if gotFile != "hello knowledge" || gotFileName != "guide.md" {
		t.Fatalf("uploaded file = %q filename = %q", gotFile, gotFileName)
	}
	if uploaded.ID != "doc-1" || uploaded.Title != "guide.md" || uploaded.ParseStatus != "pending" {
		t.Fatalf("uploaded = %+v", uploaded)
	}
}

func TestCreateKnowledgeFromFileReturnsAPIError(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"knowledge base not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "platform-key")
	_, err := client.CreateKnowledgeFromFile(context.Background(), 1, "missing", "a.md", strings.NewReader("x"))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", apiErr.StatusCode)
	}
}
