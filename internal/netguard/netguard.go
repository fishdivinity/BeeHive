// Package netguard 约束用户可控的 HTTP 目标地址。
//
// 策略在拨号时按“域名解析后的 IP + 端口”判定，因此同时覆盖 DNS 重绑定、
// IPv4/IPv6 表示法与默认端口；公网地址默认可用，回环、私网、CGNAT 等必须
// 由部署方在允许列表里显式放开，链路本地与已知云元数据地址永远拒绝。
package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrBlocked 表示目标地址被网络策略拒绝。
var ErrBlocked = errors.New("target address is not allowed by network policy")

const maxAllowRules = 256

// Policy 是允许访问的主机、IP 与 CIDR 规则集合；零值策略不额外放行任何目标。
type Policy struct {
	hostRules []hostRule
	ipRules   []ipRule
	cidrs     []*net.IPNet
}

type hostRule struct {
	host string
	port int
}

type ipRule struct {
	ip   net.IP
	port int
}

// ParseAllowlist 解析逗号分隔的放行项。
//
// 支持 host、host:port、IP、IP:port 与 CIDR；CIDR 不带端口，匹配该网段内
// 所有端口。host 只接受 ASCII 主机名。空串表示不额外放行任何私网目标。
func ParseAllowlist(raw string) (*Policy, error) {
	p := &Policy{}
	count := 0
	for token := range strings.SplitSeq(raw, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		count++
		if count > maxAllowRules {
			return nil, fmt.Errorf("network allowlist exceeds %d entries", maxAllowRules)
		}
		if err := p.add(token); err != nil {
			return nil, fmt.Errorf("invalid allowlist entry %q: %w", token, err)
		}
	}
	return p, nil
}

func (p *Policy) add(token string) error {
	if strings.Contains(token, "://") || strings.ContainsAny(token, "?#") {
		return errors.New("expected host, host:port, IP or CIDR, not a URL")
	}
	if strings.Contains(token, "/") {
		_, network, err := net.ParseCIDR(token)
		if err != nil {
			return errors.New("invalid CIDR")
		}
		p.cidrs = append(p.cidrs, network)
		return nil
	}
	if strings.HasPrefix(token, "[") {
		host, port, err := splitHostOptionalPort(token)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return errors.New("brackets are only valid for an IPv6 address")
		}
		p.ipRules = append(p.ipRules, ipRule{ip: ip, port: port})
		return nil
	}
	if ip := net.ParseIP(token); ip != nil {
		p.ipRules = append(p.ipRules, ipRule{ip: ip})
		return nil
	}
	if strings.Contains(token, ":") {
		host, portText, err := net.SplitHostPort(token)
		if err != nil {
			return errors.New("invalid host:port")
		}
		port, err := parsePort(portText)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); ip != nil {
			p.ipRules = append(p.ipRules, ipRule{ip: ip, port: port})
			return nil
		}
		if !validHostname(host) {
			return errors.New("invalid hostname")
		}
		p.hostRules = append(p.hostRules, hostRule{host: normalizeHost(host), port: port})
		return nil
	}
	if !validHostname(token) {
		return errors.New("invalid hostname")
	}
	p.hostRules = append(p.hostRules, hostRule{host: normalizeHost(token)})
	return nil
}

func splitHostOptionalPort(token string) (string, int, error) {
	if host, portText, err := net.SplitHostPort(token); err == nil {
		port, err := parsePort(portText)
		return host, port, err
	}
	if !strings.HasSuffix(token, "]") {
		return "", 0, errors.New("invalid bracketed address")
	}
	return strings.TrimSuffix(strings.TrimPrefix(token, "["), "]"), 0, nil
}

func parsePort(text string) (int, error) {
	value, err := strconv.Atoi(text)
	if err != nil || value < 1 || value > 65535 {
		return 0, errors.New("port must be between 1 and 65535")
	}
	return value, nil
}

func validHostname(raw string) bool {
	host := normalizeHost(raw)
	if host == "" || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// ValidateURL 只接受不带用户信息的 http/https 目标。
func ValidateURL(u *url.URL) error {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ErrBlocked
	}
	return nil
}

type guardedTransport struct {
	base   http.RoundTripper
	policy *Policy
}

// RoundTrip 在发出请求前校验目标 URL 是否被网络策略允许。
func (t *guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.policy == nil {
		t.policy = &Policy{}
	}
	if err := ValidateURL(req.URL); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

// HTTPClient 构造带策略的客户端：不跟随重定向、不读取环境代理，避免绕过拨号校验。
func (p *Policy) HTTPClient(verifySSL bool) *http.Client {
	if p == nil {
		p = &Policy{}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = p.DialContext
	if !verifySSL {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 对应 AI_HTTP_VERIFY_SSL=false
	}
	return &http.Client{
		Transport: &guardedTransport{base: transport, policy: p},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// DialContext 解析目标，过滤策略不允许的 IP，再直接拨号到通过检查的 IP。
func (p *Policy) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("unsupported network %q", network)
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("invalid target port")
	}
	ips, err := resolveIPs(ctx, host)
	if err != nil {
		return nil, err
	}
	allowed := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if p.permits(host, ip, port) {
			allowed = append(allowed, ip)
		}
	}
	if len(allowed) == 0 {
		return nil, ErrBlocked
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range allowed {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), portText))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrBlocked
}

func resolveIPs(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, errors.New("target resolved to no addresses")
	}
	out := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, net.IP(addr.Unmap().AsSlice()))
	}
	return out, nil
}

func (p *Policy) permits(host string, ip net.IP, port int) bool {
	if ip == nil || alwaysDeny(ip) {
		return false
	}
	if !isPrivateTarget(ip) {
		return true
	}
	if p == nil {
		return false
	}
	normalizedHost := normalizeHost(host)
	hostIsIP := net.ParseIP(host) != nil
	for _, rule := range p.hostRules {
		if !hostIsIP && rule.host == normalizedHost && (rule.port == 0 || rule.port == port) {
			return true
		}
	}
	for _, rule := range p.ipRules {
		if rule.ip.Equal(ip) && (rule.port == 0 || rule.port == port) {
			return true
		}
	}
	for _, network := range p.cidrs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

var (
	cgnat         = mustCIDR("100.64.0.0/10")
	zeroNetwork   = mustCIDR("0.0.0.0/8")
	metadataCIDRs = []*net.IPNet{
		mustCIDR("169.254.169.254/32"),
		mustCIDR("169.254.170.2/32"),
		mustCIDR("100.100.100.200/32"),
		mustCIDR("fd00:ec2::254/128"),
	}
)

func mustCIDR(raw string) *net.IPNet {
	_, network, err := net.ParseCIDR(raw)
	if err != nil {
		panic(err)
	}
	return network
}

func canonicalIP(ip net.IP) net.IP {
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

func alwaysDeny(ip net.IP) bool {
	ip = canonicalIP(ip)
	if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	if ip.Equal(net.IPv4bcast) || zeroNetwork.Contains(ip) {
		return true
	}
	for _, network := range metadataCIDRs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func isPrivateTarget(ip net.IP) bool {
	ip = canonicalIP(ip)
	return ip.IsLoopback() || ip.IsPrivate() || cgnat.Contains(ip)
}
