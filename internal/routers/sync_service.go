package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
	syncengine "github.com/fishdivinity/beehive/internal/sync"
)

// Sync 是同步端点的运行时：持有与认证服务共享的存储、时钟、版本门禁与 WS hub。
type Sync struct {
	auth   *Auth
	store  *store.Store
	engine *syncengine.Engine
	hub    *WSHub
	logger *slog.Logger
}

// SyncOptions 是同步服务的可选依赖。
type SyncOptions struct {
	Metrics               *httpx.Metrics
	AttachmentStorageRoot string
}

// SyncOption 配置同步服务构造。
type SyncOption func(*SyncOptions)

// WithSyncMetrics 注入指标注册表，用于载荷边界计数。
func WithSyncMetrics(counter *httpx.Metrics) SyncOption {
	return func(o *SyncOptions) {
		if counter != nil {
			o.Metrics = counter
		}
	}
}

// WithSyncAttachmentStorageRoot 显式覆盖同步事务级附件 GC 的存储根（默认取配置）。
func WithSyncAttachmentStorageRoot(root string) SyncOption {
	return func(o *SyncOptions) { o.AttachmentStorageRoot = root }
}

// NewSync 构造同步服务；默认接入 SQL 回执存储与成员表访问。
func NewSync(a *Auth, hub *WSHub, opts ...SyncOption) (*Sync, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("同步服务缺少认证/存储依赖")
	}
	if hub == nil {
		hub = NewWSHub(nil)
	}
	options := SyncOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	logger := loggingring.Named(a.logger, loggingring.NameSync)
	var counter payload.Counter
	if options.Metrics != nil {
		counter = options.Metrics
	}
	storageRoot := options.AttachmentStorageRoot
	if storageRoot == "" && a.cfg != nil {
		storageRoot = a.cfg.AttachmentStorageDir
	}
	// 配置目录为空时解析到与附件存储相同的默认根目录；
	// 生产环境的同步 GC 绝不能退回到无根目录的删除。
	storageRoot = attach.ResolveStorageRoot(storageRoot)
	engine, err := syncengine.New(a.st,
		syncengine.WithClock(a.now),
		syncengine.WithAttachmentStorageRoot(storageRoot),
		syncengine.WithPayloadObserver(payload.NewObserver(logger, counter)))
	if err != nil {
		return nil, err
	}
	return &Sync{
		auth:   a,
		store:  a.st,
		engine: engine,
		hub:    hub,
		logger: logger,
	}, nil
}

// Register 注册同步契约端点。
func (s *Sync) Register(r *Registrar) error {
	entries := []struct {
		id      string
		handler fiber.Handler
	}{
		{"POST /api/v1/sync/push", s.syncProtected([]string{auth.ScopeAppWrite}, s.push)},
		{"GET /api/v1/sync/pull", s.syncProtected([]string{auth.ScopeAppWrite, auth.ScopeWebRead}, s.pull)},
		{"GET /api/v1/sync/full", s.syncProtected([]string{auth.ScopeAppWrite, auth.ScopeWebRead}, s.full)},
		{"GET /api/v1/sync/ledgers", s.auth.protected([]string{auth.ScopeAppWrite, auth.ScopeWebRead}, nil, s.ledgers)},
		{"GET /ws", s.websocket},
	}
	for _, entry := range entries {
		if err := r.Handle(entry.id, entry.handler); err != nil {
			return err
		}
	}
	return nil
}

// syncProtected 复用认证与 scope 守卫，但把版本门禁推迟到同步 handler 内。
func (s *Sync) syncProtected(anyOf []string, next fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Locals(skipVersionGateKey{}, true)
		return s.auth.protected(anyOf, nil, next)(c)
	}
}

func (s *Sync) syncError(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	switch {
	case errors.Is(err, syncengine.ErrInvalidDevice):
		return httpx.NewError(http.StatusUnauthorized, "Invalid device")
	case errors.Is(err, syncengine.ErrDeviceConflict):
		return httpx.NewError(http.StatusBadRequest, "Supply only one device identifier")
	case errors.Is(err, syncengine.ErrInvalidRequest),
		errors.Is(err, syncengine.ErrMalformedPayload),
		errors.Is(err, syncengine.ErrUnknownEntity),
		errors.Is(err, syncengine.ErrInvalidLimit):
		return httpx.ValidationError([]any{map[string]any{
			"loc":  []any{"body"},
			"msg":  err.Error(),
			"type": "value_error",
		}})
	default:
		if s.logger != nil {
			s.logger.Error("同步端点内部错误", "error", err)
		}
		return httpx.NewError(http.StatusInternalServerError, "Internal server error")
	}
}

func isUpgradeRequired(err error) bool {
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr.Status == http.StatusUpgradeRequired
	}
	return false
}

func (s *Sync) versionPreTx(c fiber.Ctx, authCtx AuthContext, device *store.Device) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		return s.auth.CheckClientVersionTx(ctx, tx, c, authCtx.User.ID, authCtx.ClientType, device)
	}
}

// persistUpgradeDeviceVersion 在返回 426 前把合法请求头版本独立提交到设备行；
// 业务事务已整体回滚，但设备版本刷新按上游语义保留。
func (s *Sync) persistUpgradeDeviceVersion(c fiber.Ctx, authCtx AuthContext, device *store.Device) {
	if device == nil {
		return
	}
	if authCtx.ClientType == auth.ClientTypeWeb ||
		strings.EqualFold(strings.TrimSpace(device.Platform), "web") {
		return
	}
	headerVersion := extractClientAppVersion(c.Get(HeaderAppVersion))
	if headerVersion == "" {
		return
	}
	if _, err := s.store.SetDeviceAppVersion(c.Context(), authCtx.User.ID, device.ID, headerVersion); err != nil {
		if s.logger != nil {
			s.logger.Warn("保存 426 前设备版本失败", "user_id", authCtx.User.ID, "device_id", device.ID, "error", err)
		}
	}
}

func (s *Sync) activeDevice(ctx context.Context, userID, deviceID string) (*store.Device, error) {
	device, err := s.store.DeviceByID(ctx, userID, deviceID)
	if err != nil {
		return nil, err
	}
	if device == nil || device.RevokedAt != nil {
		return nil, syncengine.ErrInvalidDevice
	}
	return device, nil
}

type pushHTTPBody struct {
	DeviceID      string
	Changes       []syncengine.PushChange
	ReturnResults bool
}

func parsePushBody(raw []byte) (*pushHTTPBody, *httpx.APIError) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, validationError("body", "Field required")
	}
	if bytes.Equal(raw, []byte("null")) || raw[0] != '{' {
		return nil, validationError("body", "Input should be a valid JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, validationError("body", "Invalid JSON body")
	}
	out := &pushHTTPBody{}
	deviceRaw, ok := fields["device_id"]
	if !ok {
		return nil, validationError("device_id", "Field required")
	}
	if bytes.Equal(bytes.TrimSpace(deviceRaw), []byte("null")) ||
		json.Unmarshal(deviceRaw, &out.DeviceID) != nil {
		return nil, validationError("device_id", "Input should be a valid string")
	}
	changesRaw, ok := fields["changes"]
	if !ok {
		return nil, validationError("changes", "Field required")
	}
	trimmedChanges := bytes.TrimSpace(changesRaw)
	if bytes.Equal(trimmedChanges, []byte("null")) || len(trimmedChanges) == 0 || trimmedChanges[0] != '[' {
		return nil, validationError("changes", "Input should be a valid list")
	}
	if err := pyjson.DecodeUseNumber(changesRaw, &out.Changes); err != nil {
		return nil, validationError("changes", "Input should be a valid list of changes")
	}
	if out.Changes == nil {
		out.Changes = []syncengine.PushChange{}
	}
	if rr, ok := fields["return_results"]; ok {
		if bytes.Equal(bytes.TrimSpace(rr), []byte("null")) || json.Unmarshal(rr, &out.ReturnResults) != nil {
			return nil, validationError("return_results", "Input should be a valid boolean")
		}
	}
	return out, nil
}

func (s *Sync) push(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	body, apiErr := parsePushBody(c.Body())
	if apiErr != nil {
		return apiErr
	}
	ctx := c.Context()
	device, err := s.activeDevice(ctx, authCtx.User.ID, body.DeviceID)
	if err != nil {
		return s.syncError(err)
	}
	req := syncengine.PushRequest{
		DeviceID:      body.DeviceID,
		Changes:       body.Changes,
		ReturnResults: body.ReturnResults,
		PreTx:         s.versionPreTx(c, authCtx, device),
	}
	resp, err := s.engine.Push(ctx, authCtx.User.ID, req)
	if err != nil {
		if isUpgradeRequired(err) {
			s.persistUpgradeDeviceVersion(c, authCtx, device)
		}
		mapped := s.syncError(err)
		if syncHTTPStatus(mapped) >= http.StatusInternalServerError {
			s.recordDeviceSyncFailure(c, body.DeviceID, store.SyncDirectionPush, store.SyncFailureReasonServerError)
		}
		return mapped
	}
	if resp.Rejected > resp.ConflictCount {
		s.recordDeviceSyncFailure(c, body.DeviceID, store.SyncDirectionPush, store.SyncFailureReasonChangesRejected)
	} else if resp.Accepted > 0 {
		s.clearDeviceSyncFailure(c, body.DeviceID, store.SyncDirectionPush)
	}
	s.broadcastPush(authCtx.User.ID, resp)
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"results":          resp.Results,
		"accepted":         resp.Accepted,
		"rejected":         resp.Rejected,
		"conflict_count":   resp.ConflictCount,
		"conflict_samples": resp.ConflictSamples,
		"server_cursor":    resp.ServerCursor,
		"server_timestamp": httpx.FormatTime(resp.ServerTimestamp),
	})
}

func queryInt(c fiber.Ctx, key string, def int64, min, max int64) (int64, *httpx.APIError) {
	args := c.Request().URI().QueryArgs()
	if !args.Has(key) {
		return def, nil
	}
	raw := string(args.Peek(key))
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, validationError(key, "Input should be a valid integer")
	}
	if v < min || v > max {
		return 0, validationError(key, "Input should be within range")
	}
	return v, nil
}

func queryOptionalString(c fiber.Ctx, key string) *string {
	args := c.Request().URI().QueryArgs()
	if !args.Has(key) {
		return nil
	}
	v := string(args.Peek(key))
	return &v
}

func (s *Sync) pull(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	since, apiErr := queryInt(c, "since", 0, 0, 1<<62)
	if apiErr != nil {
		return apiErr
	}
	limitRaw, apiErr := queryInt(c, "limit", int64(syncengine.DefaultPullLimit), 1, int64(syncengine.MaxPullLimit))
	if apiErr != nil {
		return apiErr
	}
	deviceID := queryOptionalString(c, "device_id")
	restoreID := queryOptionalString(c, "restore_device_id")
	if deviceID != nil && restoreID != nil {
		return httpx.NewError(http.StatusBadRequest, "Supply only one device identifier")
	}
	effective := deviceID
	if restoreID != nil {
		effective = restoreID
	}
	req := syncengine.PullRequest{
		UserID:          authCtx.User.ID,
		Since:           since,
		DeviceID:        deviceID,
		Limit:           int(limitRaw),
		RestoreDeviceID: restoreID,
	}
	var device *store.Device
	if effective != nil && *effective != "" {
		ctx := c.Context()
		var err error
		device, err = s.activeDevice(ctx, authCtx.User.ID, *effective)
		if err != nil {
			return s.syncError(err)
		}
	}
	// 无 device_id / 空串 / 仅 restore 都执行版本门禁；无有效设备时 device=nil，
	// 只按请求头判断版本。
	req.PreTx = s.versionPreTx(c, authCtx, device)
	resp, err := s.engine.Pull(c.Context(), req)
	if err != nil {
		if isUpgradeRequired(err) {
			s.persistUpgradeDeviceVersion(c, authCtx, device)
		}
		mapped := s.syncError(err)
		if effective != nil && *effective != "" && syncHTTPStatus(mapped) >= http.StatusInternalServerError {
			s.recordDeviceSyncFailure(c, *effective, store.SyncDirectionPull, store.SyncFailureReasonServerError)
		}
		return mapped
	}
	if effective != nil && *effective != "" {
		s.clearDeviceSyncFailure(c, *effective, store.SyncDirectionPull)
	}
	return httpx.JSON(c, http.StatusOK, resp)
}

func syncHTTPStatus(err error) int {
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr.Status
	}
	return http.StatusInternalServerError
}

func (s *Sync) recordDeviceSyncFailure(c fiber.Ctx, deviceID, direction, reason string) {
	if deviceID == "" {
		return
	}
	ctx := context.WithoutCancel(c.Context())
	if err := s.store.RecordDeviceSyncFailure(ctx, deviceID, direction, reason, s.auth.now()); err != nil && s.logger != nil {
		s.logger.Warn("记录设备同步失败失败", "device_id", deviceID, "direction", direction, "reason", reason, "error", err)
	}
}

func (s *Sync) clearDeviceSyncFailure(c fiber.Ctx, deviceID, direction string) {
	if deviceID == "" {
		return
	}
	ctx := context.WithoutCancel(c.Context())
	if err := s.store.ClearDeviceSyncFailure(ctx, deviceID, direction); err != nil && s.logger != nil {
		s.logger.Warn("清除设备同步失败记录失败", "device_id", deviceID, "direction", direction, "error", err)
	}
}

func (s *Sync) full(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	args := c.Request().URI().QueryArgs()
	if !args.Has("ledger_id") {
		return validationError("ledger_id", "Field required")
	}
	ledgerID := string(args.Peek("ledger_id"))
	// full 无设备归属：无条件按请求头门禁（device=nil）。
	if err := s.store.WithTx(c.Context(), func(tx *sql.Tx) error {
		return s.auth.CheckClientVersionTx(c.Context(), tx, c, authCtx.User.ID, authCtx.ClientType, nil)
	}); err != nil {
		return s.syncError(err)
	}
	resp, err := s.engine.Full(c.Context(), authCtx.User.ID, ledgerID)
	if err != nil {
		return s.syncError(err)
	}
	return httpx.JSON(c, http.StatusOK, resp)
}

func (s *Sync) ledgers(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	out, err := s.engine.Ledgers(c.Context(), authCtx.User.ID)
	if err != nil {
		return s.syncError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Sync) broadcastPush(userID string, resp *syncengine.PushResponse) {
	serverTimestamp := httpx.FormatTime(resp.ServerTimestamp)
	for _, touched := range resp.TouchedLedgers {
		payload := map[string]any{
			"type":            "sync_change",
			"ledgerId":        touched.ExternalID,
			"serverCursor":    resp.ServerCursor,
			"serverTimestamp": serverTimestamp,
		}
		members, err := s.ledgerMemberUserIDs(touched.InternalID)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("WS 账本成员查询失败", "ledger_id", touched.InternalID, "error", err)
			}
			continue
		}
		for _, memberID := range members {
			if err := s.hub.BroadcastToUser(memberID, payload); err != nil && s.logger != nil {
				s.logger.Warn("WS 账本同步变更广播失败", "user_id", memberID, "ledger_id", touched.InternalID, "error", err)
			}
		}
	}
	if resp.TouchedUserGlobal {
		if err := s.hub.BroadcastToUser(userID, map[string]any{
			"type":            "sync_change",
			"ledgerId":        syncengine.UserGlobalSentinel,
			"serverCursor":    resp.ServerCursor,
			"serverTimestamp": serverTimestamp,
		}); err != nil && s.logger != nil {
			s.logger.Warn("WS 用户全局同步变更广播失败", "user_id", userID, "error", err)
		}
	}
	if len(resp.SharedEvents) == 0 {
		return
	}
	sharedLedgers, err := s.sharedLedgersOwnedBy(userID)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("WS 共享账本查询失败", "user_id", userID, "error", err)
		}
		return
	}
	for _, lg := range sharedLedgers {
		members, err := s.ledgerMembersWithRoles(lg.internalID)
		if err != nil {
			continue
		}
		for _, member := range members {
			if member.role == "owner" {
				continue
			}
			for _, ev := range resp.SharedEvents {
				payload := map[string]any{}
				maps.Copy(payload, ev.Payload)
				payload["syncId"] = ev.SyncID
				if ev.ResourceType == "account" && ev.Action != "delete" {
					payload["initialBalance"] = 0.0
				}
				if err := s.hub.BroadcastToUser(member.userID, map[string]any{
					"type":         "shared_resource_change",
					"ledgerId":     lg.externalID,
					"resourceType": ev.ResourceType,
					"action":       ev.Action,
					"payload":      payload,
				}); err != nil && s.logger != nil {
					s.logger.Warn("WS 共享资源变更广播失败", "user_id", member.userID, "ledger_id", lg.externalID, "error", err)
				}
			}
		}
	}
}

type memberRole struct {
	userID string
	role   string
}

type sharedLedger struct {
	internalID string
	externalID string
}

func (s *Sync) ledgerMemberUserIDs(ledgerID string) ([]string, error) {
	var ids []string
	err := s.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(context.Background(),
			`SELECT user_id FROM ledger_members WHERE ledger_id = ?`, ledgerID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		var ownerID string
		err = s.store.WithTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRowContext(context.Background(),
				`SELECT user_id FROM ledgers WHERE id = ?`, ledgerID).Scan(&ownerID)
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, ownerID)
	}
	return ids, nil
}

func (s *Sync) sharedLedgersOwnedBy(userID string) ([]sharedLedger, error) {
	var out []sharedLedger
	err := s.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(context.Background(), `
			SELECT l.id, l.external_id
			FROM ledgers l
			JOIN ledger_members lm ON lm.ledger_id = l.id
			WHERE l.user_id = ?
			GROUP BY l.id, l.external_id
			HAVING COUNT(lm.user_id) > 1`, userID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var lg sharedLedger
			if err := rows.Scan(&lg.internalID, &lg.externalID); err != nil {
				return err
			}
			out = append(out, lg)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Sync) ledgerMembersWithRoles(ledgerID string) ([]memberRole, error) {
	var out []memberRole
	err := s.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(context.Background(),
			`SELECT user_id, role FROM ledger_members WHERE ledger_id = ?`, ledgerID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var m memberRole
			if err := rows.Scan(&m.userID, &m.role); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}
