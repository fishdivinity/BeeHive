package routers

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/fishdivinity/beehive/internal/httpx"
)

// HeaderAppVersion 是客户端在每个已鉴权请求里携带的 App 版本头（上限 64 字符）。
const HeaderAppVersion = "X-BeeCount-App-Version"

// Cloud 兼容版本号独立于镜像 tag；三个取值与上游 1.13.1 的 /version 声明一致。
const (
	DefaultCloudCompatVersion     = "1.13.1"
	DefaultMinAppVersion          = "4.0.0"
	DefaultRecommendedAppVersion  = "4.3.0"
	clientAppVersionHeaderMaxLen  = 64
	appUpgradeRequiredMessageCode = "app_upgrade_required"
)

// VersionPolicy 是 /version 与 426 门禁共用的版本策略快照。
type VersionPolicy struct {
	CloudVersion          string
	MinAppVersion         string
	RecommendedAppVersion string
}

// LoadVersionPolicy 返回与上游 1.13.1 一致的产品兼容常量。三个版本号都参与
// 客户端升级判断，不能由部署环境或构建版本改写。
func LoadVersionPolicy() VersionPolicy {
	return VersionPolicy{
		CloudVersion:          DefaultCloudCompatVersion,
		MinAppVersion:         DefaultMinAppVersion,
		RecommendedAppVersion: DefaultRecommendedAppVersion,
	}
}

func (p VersionPolicy) normalized() VersionPolicy {
	if strings.TrimSpace(p.CloudVersion) == "" {
		p.CloudVersion = DefaultCloudCompatVersion
	}
	if strings.TrimSpace(p.MinAppVersion) == "" {
		p.MinAppVersion = DefaultMinAppVersion
	}
	if strings.TrimSpace(p.RecommendedAppVersion) == "" {
		p.RecommendedAppVersion = DefaultRecommendedAppVersion
	}
	return p
}

var semverPattern = regexp.MustCompile(`(?i)^\s*v?(\d+)\.(\d+)\.(\d+)(?:$|[+\-\s(])`)

// parseSemver 只解析前导 X.Y.Z；无法解析返回 nil。
func parseSemver(raw string) *[3]int {
	match := semverPattern.FindStringSubmatch(raw)
	if match == nil {
		return nil
	}
	parts := [3]int{}
	for i := range 3 {
		n, err := strconv.Atoi(match[i+1])
		if err != nil {
			return nil
		}
		parts[i] = n
	}
	return &parts
}

// isVersionBelow 复刻上游 is_version_below：两边都可解析、当前是正式版本（major>0）且更低。
func isVersionBelow(current, required string) bool {
	cur := parseSemver(current)
	req := parseSemver(required)
	if cur == nil || req == nil || cur[0] == 0 {
		return false
	}
	for i := range 3 {
		if cur[i] != req[i] {
			return cur[i] < req[i]
		}
	}
	return false
}

// extractClientAppVersion 读请求头并 trim/截断到 64 字符；空值返回空串。
func extractClientAppVersion(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return ""
	}
	if len(cleaned) > clientAppVersionHeaderMaxLen {
		cleaned = cleaned[:clientAppVersionHeaderMaxLen]
	}
	return cleaned
}

func appUpgradeRequiredError(policy VersionPolicy, clientVersion string) *httpx.APIError {
	policy = policy.normalized()
	apiErr := httpx.NewError(
		http.StatusUpgradeRequired,
		fmt.Sprintf("BeeCount App %s or newer is required", policy.MinAppVersion),
	)
	apiErr.Code = "APP_UPGRADE_REQUIRED"
	apiErr.Extra = map[string]any{
		"code":                    appUpgradeRequiredMessageCode,
		"server_version":          policy.CloudVersion,
		"min_app_version":         policy.MinAppVersion,
		"recommended_app_version": policy.RecommendedAppVersion,
		"client_app_version":      clientVersion,
	}
	return apiErr
}
