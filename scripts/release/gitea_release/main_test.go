package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPublishReleaseCreatesThenUpdates(t *testing.T) {
	var releaseID int64
	var created, updated bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "token test-token" {
			t.Errorf("Authorization = %q", got)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/BeeHive/releases/tags/1.0.0-alpha.1":
			if releaseID == 0 {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": releaseID})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/acme/BeeHive/releases":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("解析创建请求：%v", err)
			}
			if payload["tag_name"] != "1.0.0-alpha.1" || payload["target_commitish"] != "abcdef0123456" {
				t.Errorf("创建请求缺少标签或提交：%v", payload)
			}
			if payload["prerelease"] != true || payload["name"] != "1.0.0-alpha.1" || payload["body"] != "正文" {
				t.Errorf("创建请求字段不符：%v", payload)
			}
			created = true
			releaseID = 7
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": releaseID})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/acme/BeeHive/releases/7":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("解析更新请求：%v", err)
			}
			if _, ok := payload["tag_name"]; ok {
				t.Errorf("更新请求不应改标签：%v", payload)
			}
			if _, ok := payload["target_commitish"]; ok {
				t.Errorf("更新请求不应改提交：%v", payload)
			}
			if payload["body"] != "正文" || payload["prerelease"] != true || payload["name"] != "1.0.0-alpha.1" {
				t.Errorf("更新请求字段不符：%v", payload)
			}
			updated = true
			_ = json.NewEncoder(w).Encode(map[string]any{"id": releaseID})
		default:
			t.Errorf("未预期的请求：%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	for range 2 {
		err := publishRelease(context.Background(), client, server.URL+"/api/v1", "test-token",
			"acme/BeeHive", "1.0.0-alpha.1", "abcdef0123456", "正文")
		if err != nil {
			t.Fatalf("publishRelease：%v", err)
		}
	}
	if !created || !updated {
		t.Fatalf("创建=%t 更新=%t，期望都执行", created, updated)
	}
}

func TestPublishReleaseReportsReadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "服务异常", http.StatusInternalServerError)
	}))
	defer server.Close()

	err := publishRelease(context.Background(), server.Client(), server.URL, "test-token",
		"acme/BeeHive", "1.0.0", "abcdef0123456", "正文")
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("错误 = %v，期望包含 HTTP 500", err)
	}
}
