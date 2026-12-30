package rates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultUpstreamTimeout 与上游 httpx.Timeout(8.0) 一致。
	DefaultUpstreamTimeout = 8 * time.Second

	// SourceCustom 表示汇率来自本地手动配置。
	SourceCustom = "custom"
	// SourceFawazahmed0 表示汇率来自 fawazahmed0 数据源。
	SourceFawazahmed0 = "fawazahmed0"
	// SourceFrankfurter 表示汇率来自 Frankfurter 数据源。
	SourceFrankfurter = "frankfurter"

	fawazPathTemplate = "/npm/@fawazahmed0/currency-api@latest/v1/currencies/{base}.min.json"

	defaultFrankfurterBaseURL = "https://api.frankfurter.dev"
	maxUpstreamBodyBytes      = 8 << 20
)

var defaultFawazHosts = []string{
	"https://fastly.jsdelivr.net",
	"https://testingcf.jsdelivr.net",
	"https://cdn.jsdelivr.net",
}

// FetchedRates 是上游一次成功响应的归一化结果（1 base = x quote）。
type FetchedRates struct {
	RateDate string
	Source   string
	Rates    map[string]string
}

// UpstreamError 表示上游链全部失败；没有旧缓存时由路由层映射为 503。
type UpstreamError struct {
	Err error
}

func (e *UpstreamError) Error() string { return e.Err.Error() }
func (e *UpstreamError) Unwrap() error { return e.Err }

func (p *Proxy) fetchUpstream(ctx context.Context, base string) (FetchedRates, error) {
	errs := make([]string, 0, len(p.fawazHosts)+1)
	failed := func() error {
		return &UpstreamError{Err: errors.New("exchange rate upstreams all failed: " + strings.Join(errs, "; "))}
	}

	if custom := p.upstream; custom != "" {
		if containsForbiddenUpstream(custom) {
			errs = append(errs, "custom: open.er-api.com is forbidden")
			return FetchedRates{}, failed()
		}
		url := strings.TrimRight(custom, "/") + "/v1/latest?base=" + strings.ToUpper(base)
		fetched, err := p.fetchFlat(ctx, url, SourceCustom)
		if err == nil {
			return fetched, nil
		}
		errs = append(errs, "custom: "+err.Error())
		return FetchedRates{}, failed()
	}

	for _, host := range p.fawazHosts {
		host = strings.TrimRight(host, "/")
		url := host + strings.ReplaceAll(fawazPathTemplate, "{base}", strings.ToLower(base))
		fetched, err := p.fetchFawaz(ctx, url, base)
		if err == nil {
			return fetched, nil
		}
		errs = append(errs, host+": "+err.Error())
	}

	url := strings.TrimRight(p.frankfurterBaseURL, "/") + "/v1/latest?base=" + strings.ToUpper(base)
	fetched, err := p.fetchFlat(ctx, url, SourceFrankfurter)
	if err == nil {
		return fetched, nil
	}
	errs = append(errs, "frankfurter: "+err.Error())
	return FetchedRates{}, failed()
}

func containsForbiddenUpstream(raw string) bool {
	return strings.Contains(strings.ToLower(raw), "open.er-api.com")
}

// wrapHTTPClient 浅拷贝注入的 client 并包装 CheckRedirect，避免改写调用方实例。
func wrapHTTPClient(client *http.Client, timeout time.Duration) *http.Client {
	base := client
	if base == nil {
		base = &http.Client{Timeout: timeout}
	}
	cloned := *base
	originalCheck := cloned.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if originalCheck != nil {
			if err := originalCheck(req, via); err != nil {
				return err
			}
		}
		if containsForbiddenUpstream(req.URL.String()) {
			return fmt.Errorf("redirect to forbidden exchange rate upstream: %s", req.URL.Host)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &cloned
}

func (p *Proxy) fetchFlat(ctx context.Context, url, source string) (FetchedRates, error) {
	var data map[string]any
	if err := p.fetchJSON(ctx, url, &data); err != nil {
		return FetchedRates{}, err
	}
	if data == nil {
		return FetchedRates{}, errors.New("upstream response is not an object")
	}
	date, ok := data["date"]
	if !ok {
		return FetchedRates{}, errors.New("missing date")
	}
	rawRates, ok := data["rates"].(map[string]any)
	if !ok {
		return FetchedRates{}, errors.New("missing rates")
	}
	return FetchedRates{
		RateDate: stringifyValue(date),
		Source:   source,
		Rates:    normalizeRates(rawRates),
	}, nil
}

func (p *Proxy) fetchFawaz(ctx context.Context, url, base string) (FetchedRates, error) {
	var data map[string]any
	if err := p.fetchJSON(ctx, url, &data); err != nil {
		return FetchedRates{}, err
	}
	if data == nil {
		return FetchedRates{}, errors.New("upstream response is not an object")
	}
	date, ok := data["date"]
	if !ok {
		return FetchedRates{}, errors.New("missing date")
	}
	key := strings.ToLower(base)
	rawRates, ok := data[key].(map[string]any)
	if !ok {
		return FetchedRates{}, fmt.Errorf("missing rates for %s", key)
	}
	return FetchedRates{
		RateDate: stringifyValue(date),
		Source:   SourceFawazahmed0,
		Rates:    normalizeRates(rawRates),
	}, nil
}

func (p *Proxy) fetchJSON(ctx context.Context, url string, dst any) error {
	reqCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBodyBytes))
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	return dec.Decode(dst)
}

func normalizeRates(raw map[string]any) map[string]string {
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		out[strings.ToUpper(key)] = stringifyValue(value)
	}
	return out
}

// stringifyValue 复刻上游 str(v)：数字保留 JSON 原始文本，避免 1.0 被格式化成本不该有的 "1"。
func stringifyValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	default:
		return fmt.Sprint(v)
	}
}
