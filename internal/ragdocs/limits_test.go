package ragdocs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestFetchRejectsDeclaredOversizedDownloads(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/"+hashFilename) {
			w.Header().Set("Content-Length", "65537")
		} else {
			w.Header().Set("Content-Length", "67108865")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	svc, err := New(Options{
		SourceURL:      server.URL,
		HTTPClient:     server.Client(),
		EmbeddingModel: "test-model",
		CacheDir:       filepath.Join(t.TempDir(), "cache"),
		BundledDir:     t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.fetch(context.Background(), hashFilename); err == nil || !strings.Contains(err.Error(), "exceeds download limit") {
		t.Fatalf("hash fetch err = %v", err)
	}
	if _, err := svc.fetch(context.Background(), indexFiles[0]); err == nil || !strings.Contains(err.Error(), "exceeds download limit") {
		t.Fatalf("index fetch err = %v", err)
	}
}
