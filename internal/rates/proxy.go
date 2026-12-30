package rates

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

// ExchangeRatesResponse 是 GET /read/exchange-rates 的响应体，字段与上游 ExchangeRatesOut 一致。
type ExchangeRatesResponse struct {
	Base      string            `json:"base"`
	RateDate  string            `json:"rate_date"`
	Source    string            `json:"source"`
	FetchedAt string            `json:"fetched_at"`
	Stale     bool              `json:"stale"`
	Rates     map[string]string `json:"rates"`
}

// Proxy 是读写路径共用的真实汇率代理：上游抓取 + 共享缓存核心。
type Proxy struct {
	cache              *cacheCore
	client             *http.Client
	timeout            time.Duration
	upstream           string
	fawazHosts         []string
	frankfurterBaseURL string

	// 构造期配置，NewProxy 末尾交给 cacheCore。
	ttl time.Duration
	now func() time.Time
}

// ProxyOption 是构造 Proxy 的可选依赖；HTTP client/上游地址供测试注入 fake。
type ProxyOption func(*Proxy)

// WithProxyTTL 设置代理缓存的有效期。
func WithProxyTTL(d time.Duration) ProxyOption {
	return func(p *Proxy) { p.ttl = d }
}

// WithProxyClock 注入代理使用的时钟。
func WithProxyClock(clock func() time.Time) ProxyOption {
	return func(p *Proxy) {
		if clock != nil {
			p.now = clock
		}
	}
}

// WithProxyHTTPClient 注入代理使用的 HTTP 客户端。
func WithProxyHTTPClient(client *http.Client) ProxyOption {
	return func(p *Proxy) {
		if client != nil {
			p.client = client
		}
	}
}

// WithProxyTimeout 设置访问上游的超时时间。
func WithProxyTimeout(d time.Duration) ProxyOption {
	return func(p *Proxy) {
		if d > 0 {
			p.timeout = d
		}
	}
}

// WithProxyUpstream 设置上游汇率地址模板。
func WithProxyUpstream(url string) ProxyOption {
	return func(p *Proxy) { p.upstream = url }
}

// WithProxyFawazHosts 设置 fawazahmed0 数据源的主机列表。
func WithProxyFawazHosts(hosts ...string) ProxyOption {
	return func(p *Proxy) {
		if len(hosts) > 0 {
			p.fawazHosts = append([]string(nil), hosts...)
		}
	}
}

// WithProxyFrankfurterBaseURL 设置 Frankfurter 数据源的基址。
func WithProxyFrankfurterBaseURL(url string) ProxyOption {
	return func(p *Proxy) {
		if strings.TrimSpace(url) != "" {
			p.frankfurterBaseURL = strings.TrimSpace(url)
		}
	}
}

// NewProxy 构造读写共用的汇率代理。默认 12h TTL、8s 上游超时、跟随重定向。
func NewProxy(db DBTX, opts ...ProxyOption) *Proxy {
	p := &Proxy{
		ttl:                DefaultTTL,
		now:                func() time.Time { return time.Now().UTC() },
		timeout:            DefaultUpstreamTimeout,
		fawazHosts:         append([]string(nil), defaultFawazHosts...),
		frankfurterBaseURL: defaultFrankfurterBaseURL,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	p.client = wrapHTTPClient(p.client, p.timeout)
	p.cache = newCacheCore(db, p.ttl, p.now)
	return p
}

func (s cacheSnapshot) response(stale bool) ExchangeRatesResponse {
	return ExchangeRatesResponse{
		Base:      s.base,
		RateDate:  s.rateDate,
		Source:    s.source,
		FetchedAt: httpx.FormatTime(s.fetchedAt),
		Stale:     stale,
		Rates:     cloneRates(s.rates),
	}
}

// GetExchangeRates 返回缓存优先的汇率快照；过期时单飞刷新，全挂且无旧行返回 UpstreamError。
func (p *Proxy) GetExchangeRates(ctx context.Context, base string) (ExchangeRatesResponse, error) {
	base = strings.ToUpper(strings.TrimSpace(base))
	if base == "" {
		return ExchangeRatesResponse{}, &UpstreamError{Err: errors.New("exchange rate base is required")}
	}
	snapshot, stale, err := p.cache.get(ctx, base, p.fetchUpstream)
	if err != nil {
		return ExchangeRatesResponse{}, err
	}
	return snapshot.response(stale), nil
}

// Rates 是写路径消费方接口：同一缓存核心取快照后解析为 >0 的 float 表。
func (p *Proxy) Rates(ctx context.Context, base string) (map[string]float64, error) {
	base = strings.ToUpper(strings.TrimSpace(base))
	if base == "" {
		return nil, errors.New("exchange rate base is required")
	}
	snapshot, _, err := p.cache.get(ctx, base, p.fetchUpstream)
	if err != nil {
		return nil, err
	}
	return snapshot.floats(), nil
}
