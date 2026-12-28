package routers

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/contract"
)

// 契约里两条前端回退端点。Fiber 用一条通配路由表达它们，所以不走上册流程。
const (
	spaRootID     = "GET /"
	spaFallbackID = "GET /{full_path:path}"
)

// Registrar 是路由注册的唯一入口，同时是契约端点表的账本。
type Registrar struct {
	app         *fiber.App
	all         map[string]contract.Endpoint
	mounted     map[string]bool
	skipped     map[string]string
	routes      map[string]string
	ids         []string
	apiPrefix   string
	spaExpected bool
	spaDone     bool
	notFoundSet bool
}

// NewRegistrar 用契约端点表建注册器。
//
// apiPrefix 是实例实际使用的前缀（可配），契约里的路径按默认前缀记录，
// 注册时改写。spaExpected 表示是否部署了前端：没部署时那两条回退端点不适用。
func NewRegistrar(app *fiber.App, apiPrefix string, spaExpected bool) (*Registrar, error) {
	if len(contract.Endpoints) == 0 {
		return nil, fmt.Errorf("契约端点表为空：生成物缺失或未重新生成")
	}
	all := make(map[string]contract.Endpoint, len(contract.Endpoints))
	ids := make([]string, 0, len(contract.Endpoints))
	for _, endpoint := range contract.Endpoints {
		if _, duplicate := all[endpoint.ID]; duplicate {
			return nil, fmt.Errorf("契约端点表里 %s 重复", endpoint.ID)
		}
		if _, err := contract.ParseScope(endpoint.Scope); err != nil {
			return nil, fmt.Errorf("端点 %s：%w", endpoint.ID, err)
		}
		if !supportedMethod(endpoint.Method) {
			return nil, fmt.Errorf("端点 %s 的方法 %q 无法注册", endpoint.ID, endpoint.Method)
		}
		all[endpoint.ID] = endpoint
		ids = append(ids, endpoint.ID)
	}
	sort.Strings(ids)
	if apiPrefix == "" {
		apiPrefix = "/api/v1"
	}
	return &Registrar{
		app:         app,
		all:         all,
		mounted:     map[string]bool{},
		skipped:     map[string]string{},
		routes:      map[string]string{},
		ids:         ids,
		apiPrefix:   apiPrefix,
		spaExpected: spaExpected,
	}, nil
}

// Handle 注册一个契约端点。ID 用契约里的写法，例如 "POST /api/v1/sync/push"。
func (r *Registrar) Handle(id string, handler fiber.Handler) error {
	endpoint, known := r.all[id]
	if !known {
		return fmt.Errorf("端点 %s 不在契约端点表里", id)
	}
	if r.mounted[id] {
		return fmt.Errorf("端点 %s 被注册了两次", id)
	}
	if r.spaDone {
		return fmt.Errorf("端点 %s 在前端兜底之后注册：兜底会把它吞掉", id)
	}
	if r.notFoundSet {
		return fmt.Errorf("端点 %s 在兜底 404 之后注册：兜底会把它吞掉", id)
	}
	if id == spaRootID || id == spaFallbackID {
		return fmt.Errorf("端点 %s 只能由 RegisterSPA 注册", id)
	}
	route := toFiberPath(r.actualPath(endpoint.Path))
	routeKey := endpoint.Method + " " + route
	if owner, duplicate := r.routes[routeKey]; duplicate {
		return fmt.Errorf("路由 %s 与 %s 撞车", routeKey, owner)
	}
	r.routes[routeKey] = id
	register(r.app, endpoint.Method, route, handler)
	r.mounted[id] = true
	return nil
}

// MustHandle 是 Handle 的启动期版本：注册失败没有恢复余地。
func (r *Registrar) MustHandle(id string, handler fiber.Handler) {
	if err := r.Handle(id, handler); err != nil {
		panic(err)
	}
}

// RegisterSPA 注册前端回退路由，必须晚于全部业务端点：它是 catch-all，会匹配后面注册的所有路径。
func (r *Registrar) RegisterSPA(handler fiber.Handler) error {
	if r.spaDone {
		return fmt.Errorf("前端兜底重复注册")
	}
	for _, id := range []string{spaRootID, spaFallbackID} {
		if _, exists := r.all[id]; !exists {
			return fmt.Errorf("契约里没有 %s，前端兜底无法对账", id)
		}
	}
	r.app.Get("/*", handler)
	r.mounted[spaRootID] = true
	r.mounted[spaFallbackID] = true
	r.spaDone = true
	return nil
}

// RegisterNotFound 注册默认 404。必须是最后一次注册：它匹配所有方法的所有路径。
//
// 没有它，未匹配的请求会拿到 Fiber 的纯文本 404，与其余响应的信封形状不一致。
func (r *Registrar) RegisterNotFound(handler fiber.Handler) error {
	if r.notFoundSet {
		return fmt.Errorf("兜底 404 重复注册")
	}
	if r.spaExpected && !r.spaDone {
		return fmt.Errorf("兜底 404 必须在前端兜底之后注册")
	}
	r.app.All("/*", handler)
	r.notFoundSet = true
	return nil
}

// Finish 核对契约账本。
//
// 三类问题在这里暴露：既未实现也未登记的端点、方法无法注册的端点，
// 以及整组实现完之后忘记清理的未实现登记。
func (r *Registrar) Finish() error {
	if r.spaExpected && !r.spaDone {
		return fmt.Errorf("部署了静态目录但没有注册前端兜底端点")
	}
	if !r.spaExpected {
		reason := "未部署前端静态目录"
		r.skipped[spaRootID] = reason
		r.skipped[spaFallbackID] = reason
	}
	var missing []string
	for _, id := range r.ids {
		if r.mounted[id] || r.skipped[id] != "" {
			continue
		}
		if pendingEndpointGroup(id) != "" {
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) > 0 {
		return fmt.Errorf("有 %d 个契约端点既未实现也未登记：%s",
			len(missing), strings.Join(truncate(missing, 10), "、"))
	}
	for _, group := range pendingGroups {
		if !r.groupHasPending(group) {
			return fmt.Errorf("未实现登记分组 %s 已全部实现，请删除该条登记", group.Name)
		}
	}
	return nil
}

// Pending 返回各未实现分组还剩多少端点未实现，用于启动横幅与诊断。
func (r *Registrar) Pending() map[string]int {
	out := map[string]int{}
	for _, id := range r.ids {
		if r.mounted[id] || r.skipped[id] != "" {
			continue
		}
		if group := pendingEndpointGroup(id); group != "" {
			out[group]++
		}
	}
	return out
}

// groupHasPending 判断某个登记分组是否仍然覆盖着未实现的端点。
func (r *Registrar) groupHasPending(group pendingGroup) bool {
	for _, id := range r.ids {
		if r.mounted[id] || r.skipped[id] != "" {
			continue
		}
		if group.covers(id) {
			return true
		}
	}
	return false
}

// actualPath 把契约路径里的默认前缀换成实例配置的前缀。
func (r *Registrar) actualPath(contractPath string) string {
	if r.apiPrefix == "/api/v1" {
		return contractPath
	}
	if after, ok := strings.CutPrefix(contractPath, "/api/v1"); ok {
		return r.apiPrefix + after
	}
	return contractPath
}

// toFiberPath 把契约里的 FastAPI 路径模板 `{name}` 转成 Fiber 的 `:name`；
// `{name:path}` 转成 Fiber 通配符 `*`。注册器是唯一接触框架路由语法的位置。
func toFiberPath(contractPath string) string {
	var out strings.Builder
	out.Grow(len(contractPath))
	for i := 0; i < len(contractPath); {
		if contractPath[i] != '{' {
			out.WriteByte(contractPath[i])
			i++
			continue
		}
		end := strings.IndexByte(contractPath[i:], '}')
		if end < 0 {
			out.WriteString(contractPath[i:])
			break
		}
		spec := contractPath[i+1 : i+end]
		name, kind, _ := strings.Cut(spec, ":")
		if kind == "path" || kind == "*" {
			out.WriteByte('*')
		} else if name != "" {
			out.WriteByte(':')
			out.WriteString(name)
		}
		i += end + 1
	}
	return out.String()
}

func register(app *fiber.App, method string, path string, handler fiber.Handler) {
	switch method {
	case fiber.MethodGet:
		app.Get(path, handler)
	case fiber.MethodPost:
		app.Post(path, handler)
	case fiber.MethodPut:
		app.Put(path, handler)
	case fiber.MethodPatch:
		app.Patch(path, handler)
	case fiber.MethodDelete:
		app.Delete(path, handler)
	}
}

func supportedMethod(method string) bool {
	switch method {
	case fiber.MethodGet, fiber.MethodPost, fiber.MethodPut, fiber.MethodPatch, fiber.MethodDelete:
		return true
	default:
		return false
	}
}

func truncate(items []string, limit int) []string {
	if len(items) <= limit {
		return items
	}
	return append(items[:limit:limit], fmt.Sprintf("…还有 %d 个", len(items)-limit))
}
