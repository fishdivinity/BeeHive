package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// EmbeddingUnavailableMessage 对齐上游 EmbeddingNotConfiguredError 文案。
const EmbeddingUnavailableMessage = "EMBEDDING_API_KEY 未配置;请在 .env 文件或环境变量设置 SiliconFlow / OpenAI key"

// EmbeddingConfig 是服务端 embedding 调用配置。
type EmbeddingConfig struct {
	BaseURL    string
	APIKey     string
	Model      string
	Timeout    time.Duration
	HTTPClient *http.Client
}

func floatFromJSON(v any) (float64, error) {
	switch t := v.(type) {
	case float64:
		return t, nil
	case int64:
		return float64(t), nil
	case int:
		return float64(t), nil
	case bool:
		if t {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		return t.Float64()
	default:
		return 0, fmt.Errorf("embedding value is not numeric (%s)", pythonTypeName(v))
	}
}

// EmbedQuery 对齐 provider_client.embed_query：
// 空 key → EmbeddingUnavailableError；非 2xx / 网络 / 解析 / shape 异常都是上游未捕获 500。
func EmbedQuery(ctx context.Context, cfg EmbeddingConfig, query string) ([]float64, error) {
	if cfg.APIKey == "" {
		return nil, &EmbeddingUnavailableError{Message: EmbeddingUnavailableMessage}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	url := strings.TrimRight(cfg.BaseURL, "/") + "/embeddings"
	payload, err := json.Marshal(map[string]any{"model": cfg.Model, "input": query})
	if err != nil {
		return nil, err
	}
	resp, err := doPostRaw(ctx, cfg.HTTPClient, url, map[string]string{
		"Authorization": "Bearer " + cfg.APIKey,
		"Content-Type":  "application/json",
	}, payload, timeout)
	if err != nil {
		return nil, &InternalError{Message: err.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &InternalError{Message: fmt.Sprintf("embedding request failed: HTTP %d", resp.StatusCode)}
	}
	parsed, err := ParseJSONValue(resp.Text())
	if err != nil {
		return nil, &InternalError{Message: fmt.Sprintf("embedding response invalid JSON: %s", err.Error())}
	}
	top, ok := parsed.(*Object)
	if !ok {
		return nil, &InternalError{Message: "embedding response shape invalid"}
	}
	rawData, ok := top.Get("data")
	if !ok {
		return nil, &InternalError{Message: "embedding response missing data"}
	}
	data, ok := rawData.([]any)
	if !ok || len(data) == 0 {
		return nil, &InternalError{Message: "embedding response data empty"}
	}
	first, ok := asObject(data[0])
	if !ok {
		return nil, &InternalError{Message: "embedding response item invalid"}
	}
	rawEmbedding, ok := first.Get("embedding")
	if !ok {
		return nil, &InternalError{Message: "embedding response missing embedding"}
	}
	list, ok := rawEmbedding.([]any)
	if !ok {
		if rawEmbedding == nil {
			return nil, &InternalError{Message: "embedding API 返回 shape 异常"}
		}
		return nil, &InternalError{Message: "embedding API 返回 shape 异常"}
	}
	out := make([]float64, len(list))
	for i, item := range list {
		f, err := floatFromJSON(item)
		if err != nil {
			return nil, &InternalError{Message: err.Error()}
		}
		out[i] = f
	}
	return out, nil
}

// IsEmbeddingUnavailable 判断错误是否为未配置 key。
func IsEmbeddingUnavailable(err error) bool {
	var target *EmbeddingUnavailableError
	return errors.As(err, &target)
}
