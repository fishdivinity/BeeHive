// Command gitea_release 创建或更新与当前 tag 对应的说明型 Release。
//
// 只写发布说明，不上传产物；同一 tag 重跑时更新同名 Release，便于标签推送重试。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type release struct {
	ID int64 `json:"id"`
}

type releasePayload struct {
	TagName      string `json:"tag_name,omitempty"`
	TargetCommit string `json:"target_commitish,omitempty"`
	Name         string `json:"name"`
	Body         string `json:"body"`
	Draft        bool   `json:"draft"`
	Prerelease   bool   `json:"prerelease"`
}

func main() {
	api := flag.String("api", "", "Gitea API 地址（含 /api/v1）")
	repo := flag.String("repo", "", "仓库 owner/name")
	tag := flag.String("tag", "", "发布标签")
	commit := flag.String("commit", "", "标签指向的提交")
	notes := flag.String("notes", "", "Release 正文文件")
	flag.Parse()

	token := strings.TrimSpace(os.Getenv("GITEA_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if err := run(*api, token, *repo, *tag, *commit, *notes); err != nil {
		fmt.Fprintln(os.Stderr, "发布 Gitea Release：", err)
		os.Exit(1)
	}
}

func run(apiBase, token, repo, tag, commit, notesPath string) error {
	if strings.TrimSpace(token) == "" {
		return errors.New("缺少 Gitea token：请配置有仓库写权限的 RELEASE_TOKEN Secret，或确认内置作业令牌有写权限")
	}
	notes, err := os.ReadFile(notesPath)
	if err != nil {
		return fmt.Errorf("读取发布说明：%w", err)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	return publishRelease(context.Background(), client, apiBase, token, repo, tag, commit, string(notes))
}

func publishRelease(ctx context.Context, client *http.Client, apiBase, token, repo, tag, commit, notes string) error {
	if strings.TrimSpace(apiBase) == "" {
		return errors.New("API 地址为空")
	}
	if strings.TrimSpace(tag) == "" {
		return errors.New("标签为空")
	}
	if strings.TrimSpace(commit) == "" {
		return errors.New("提交为空")
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("仓库必须为 owner/name：%q", repo)
	}

	releasesURL := fmt.Sprintf("%s/repos/%s/%s/releases",
		strings.TrimRight(apiBase, "/"), url.PathEscape(owner), url.PathEscape(name))
	status, body, err := request(ctx, client, http.MethodGet,
		releasesURL+"/tags/"+url.PathEscape(tag), token, nil)
	if err != nil {
		return fmt.Errorf("读取 Release：%w", err)
	}

	payload := releasePayload{
		Name:       tag,
		Body:       notes,
		Draft:      false,
		Prerelease: strings.Contains(tag, "-"),
	}
	method := http.MethodPost
	endpoint := releasesURL
	switch status {
	case http.StatusOK:
		var existing release
		if err := json.Unmarshal(body, &existing); err != nil {
			return fmt.Errorf("解析 Release：%w", err)
		}
		if existing.ID == 0 {
			return errors.New("缺少 Release id")
		}
		method = http.MethodPatch
		endpoint = releasesURL + "/" + strconv.FormatInt(existing.ID, 10)
	case http.StatusNotFound:
		payload.TagName = tag
		payload.TargetCommit = commit
	default:
		return apiError("读取 Release", status, body)
	}

	status, body, err = request(ctx, client, method, endpoint, token, &payload)
	if err != nil {
		return fmt.Errorf("写入 Release：%w", err)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return apiError("写入 Release", status, body)
	}
	return nil
}

func request(ctx context.Context, client *http.Client, method, endpoint, token string, payload *releasePayload) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "beehive-release")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, responseBody, nil
}

func apiError(action string, status int, body []byte) error {
	text := strings.TrimSpace(string(body))
	if runes := []rune(text); len(runes) > 500 {
		text = string(runes[:500])
	}
	if text == "" {
		return fmt.Errorf("%s：HTTP %d", action, status)
	}
	return fmt.Errorf("%s：HTTP %d：%s", action, status, text)
}
