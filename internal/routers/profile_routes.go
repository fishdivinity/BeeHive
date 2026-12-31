package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	prof "github.com/fishdivinity/beehive/internal/profile"
)

// Profile 是资料/头像/mcp-calls 端点的运行时。
type Profile struct {
	auth        *Auth
	hub         *WSHub
	svc         *prof.Service
	logger      *slog.Logger
	readScope   contract.ScopeExpr
	patchScope  contract.ScopeExpr
	mcpScope    contract.ScopeExpr
	annualScope contract.ScopeExpr
}

// ProfileOption 配置 Profile 构造。
type ProfileOption func(*Profile)

// WithProfileService 注入资料服务（测试/自定义根目录/前缀）。
func WithProfileService(svc *prof.Service) ProfileOption {
	return func(p *Profile) {
		if svc != nil {
			p.svc = svc
		}
	}
}

// WithProfileLogger 注入日志。
func WithProfileLogger(logger *slog.Logger) ProfileOption {
	return func(p *Profile) {
		if logger != nil {
			p.logger = logger
		}
	}
}

// NewProfile 构造资料路由运行时。
func NewProfile(a *Auth, hub *WSHub, cfg *config.Config, opts ...ProfileOption) (*Profile, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("资料服务缺少认证/存储依赖")
	}
	if cfg == nil {
		cfg = a.cfg
	}
	if hub == nil {
		hub = NewWSHub(nil)
	}
	readScope, err := contract.ParseScope("any(app_write,web_read,web_write,ops_write)")
	if err != nil {
		return nil, err
	}
	patchScope, err := contract.ParseScope("any(app_write,web_write,ops_write)")
	if err != nil {
		return nil, err
	}
	mcpScope, err := contract.ParseScope("any(app_write,web_read,web_write)")
	if err != nil {
		return nil, err
	}
	annualScope, err := contract.ParseScope("any(app_write,web_write)")
	if err != nil {
		return nil, err
	}
	logger := loggingring.Named(a.logger, loggingring.NameProfile)
	root := "./data/attachments"
	prefix := "/api/v1"
	if cfg != nil {
		if strings.TrimSpace(cfg.AttachmentStorageDir) != "" {
			root = cfg.AttachmentStorageDir
		}
		prefix = cfg.APIPrefixOrDefault()
	}
	svc := prof.New(a.st,
		prof.WithRoot(root),
		prof.WithPrefix(prefix),
		prof.WithClock(a.now),
		prof.WithLogger(logger))
	out := &Profile{
		auth:        a,
		hub:         hub,
		svc:         svc,
		logger:      logger,
		readScope:   readScope,
		patchScope:  patchScope,
		mcpScope:    mcpScope,
		annualScope: annualScope,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(out)
		}
	}
	return out, nil
}

// Register 注册 5 条资料域契约端点（含 mcp-calls）。
func (p *Profile) Register(r *Registrar) error {
	entries := []struct {
		id      string
		guard   *contract.ScopeExpr
		handler fiber.Handler
	}{
		{"GET /api/v1/profile/me", &p.readScope, p.getMe},
		{"PATCH /api/v1/profile/me", &p.patchScope, p.patchMe},
		{"POST /api/v1/profile/avatar", &p.patchScope, p.uploadAvatar},
		{"GET /api/v1/profile/avatar/{user_id}", nil, p.downloadAvatar},
		{"GET /api/v1/profile/mcp-calls", &p.mcpScope, p.listMCPCalls},
		{"POST /api/v1/profile/annual-reminder", &p.annualScope, p.annualReminder},
	}
	for _, entry := range entries {
		var handler fiber.Handler
		if entry.guard == nil {
			handler = entry.handler
		} else {
			handler = p.auth.protectedScope(*entry.guard, entry.handler)
		}
		if err := r.Handle(entry.id, handler); err != nil {
			return err
		}
	}
	return nil
}

func (p *Profile) broadcast(userID string, payload map[string]any) {
	if p.hub == nil {
		return
	}
	message := make(map[string]any, len(payload)+1)
	message["type"] = "profile_change"
	maps.Copy(message, payload)
	_ = p.hub.BroadcastToUser(userID, message)
}

func (p *Profile) internalError(err error) error {
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	if p.logger != nil {
		p.logger.Error("资料端点内部错误", "error", err)
	}
	return httpx.NewError(http.StatusInternalServerError, "Internal server error")
}

func queryValidationError(field, message string) *httpx.APIError {
	return httpx.ValidationError([]any{map[string]any{
		"loc":  []any{"query", field},
		"msg":  message,
		"type": "value_error",
	}})
}

func (p *Profile) getMe(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	out, err := p.svc.Get(c.Context(), authCtx.User.ID, authCtx.User.Email)
	if err != nil {
		return p.internalError(err)
	}
	return httpx.JSON(c, http.StatusOK, out.Out())
}

func decodeProfilePatch(c fiber.Ctx) (map[string]any, *httpx.APIError) {
	raw := bytes.TrimSpace(c.Body())
	if len(raw) == 0 {
		return nil, validationError("body", "Field required")
	}
	if raw[0] != '{' {
		return nil, validationError("body", "Input should be a valid dictionary or object to extract fields from")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, validationError("body", "Invalid JSON body")
	}
	if err := dec.Decode(new(any)); err == nil {
		return nil, validationError("body", "Invalid JSON body")
	} else if !errors.Is(err, io.EOF) {
		return nil, validationError("body", "Invalid JSON body")
	}
	return obj, nil
}

func (p *Profile) patchMe(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	obj, apiErr := decodeProfilePatch(c)
	if apiErr != nil {
		return apiErr
	}
	in, verr := prof.BuildPatch(obj)
	if verr != nil {
		return validationError(verr.Field, verr.Message)
	}
	out, err := p.svc.Update(c.Context(), authCtx.User.ID, authCtx.User.Email, in)
	if err != nil {
		return p.internalError(err)
	}
	p.broadcast(authCtx.User.ID, out.PatchBroadcast(in.GitHubCommunity != nil))
	return httpx.JSON(c, http.StatusOK, out.Out())
}

func (p *Profile) uploadAvatar(c fiber.Ctx) error {
	form, apiErr := parseMultipart(c)
	if apiErr != nil {
		return apiErr
	}
	fh, apiErr := formFile(form, "file")
	if apiErr != nil {
		return apiErr
	}
	data, tooLarge, apiErr := readUploadFileLimited(fh, p.svc.AvatarMaxBytes())
	if apiErr != nil {
		return apiErr
	}
	if tooLarge {
		return httpx.NewError(http.StatusRequestEntityTooLarge, "Profile avatar upload too large")
	}
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	out, updated, err := p.svc.UploadAvatar(c.Context(), authCtx.User.ID, fh.Filename,
		fh.Header.Get("Content-Type"), data)
	if err != nil {
		switch {
		case errors.Is(err, prof.ErrAvatarFormatInvalid):
			return httpx.NewError(http.StatusBadRequest, "Profile avatar format invalid")
		case errors.Is(err, prof.ErrAvatarFileEmpty):
			return httpx.NewError(http.StatusBadRequest, "Profile avatar file is empty")
		case errors.Is(err, prof.ErrAvatarTooLarge):
			return httpx.NewError(http.StatusRequestEntityTooLarge, "Profile avatar upload too large")
		}
		return p.internalError(err)
	}
	if updated != nil {
		if updated.Email == "" {
			updated.Email = authCtx.User.Email
		}
		p.broadcast(authCtx.User.ID, updated.AvatarBroadcast())
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"avatar_url":     out.AvatarURL,
		"avatar_version": out.AvatarVersion,
	})
}

func (p *Profile) downloadAvatar(c fiber.Ctx) error {
	userID := c.Params("user_id")
	file, err := p.svc.DownloadAvatar(c.Context(), userID)
	if err != nil {
		if errors.Is(err, prof.ErrAvatarNotFound) {
			return httpx.NewError(http.StatusNotFound, "Profile avatar not found")
		}
		return p.internalError(err)
	}
	hasVersion := strings.TrimSpace(c.Query("v")) != ""
	c.Set(fiber.HeaderContentType, file.MimeType)
	c.Set(fiber.HeaderCacheControl, prof.AvatarCacheControl(hasVersion))
	if disposition := mime.FormatMediaType("attachment", map[string]string{"filename": file.FileName}); disposition != "" {
		c.Set(fiber.HeaderContentDisposition, disposition)
	}
	return c.Status(http.StatusOK).Send(file.Data)
}

func (p *Profile) listMCPCalls(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	filter := prof.MCPCallFilter{Limit: 50, Offset: 0}
	if sharedQueryHas(c, "limit") {
		n, ok := sharedParseLaxIntString(sharedQueryString(c, "limit"))
		if !ok {
			return queryValidationError("limit", "Input should be a valid integer")
		}
		if n < 1 {
			return queryValidationError("limit", "Input should be greater than or equal to 1")
		}
		if n > 200 {
			return queryValidationError("limit", "Input should be less than or equal to 200")
		}
		filter.Limit = int(n)
	}
	if sharedQueryHas(c, "offset") {
		n, ok := sharedParseLaxIntString(sharedQueryString(c, "offset"))
		if !ok {
			return queryValidationError("offset", "Input should be a valid integer")
		}
		if n < 0 {
			return queryValidationError("offset", "Input should be greater than or equal to 0")
		}
		filter.Offset = int(n)
	}
	if sharedQueryHas(c, "status") {
		raw := sharedQueryString(c, "status")
		if raw != "ok" && raw != "error" {
			return queryValidationError("status", "String should match pattern '^(ok|error)$'")
		}
		filter.Status = raw
	}
	filter.ToolName = c.Query("tool_name")
	filter.PatID = c.Query("pat_id")
	out, err := p.svc.ListMCPCalls(c.Context(), authCtx.User.ID, filter)
	if err != nil {
		return p.internalError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}
