package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// OnlineDevice 是 GET /admin/devices/online 里的设备项（camelCase）。
type OnlineDevice struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	LastSeenAt string `json:"lastSeenAt"`
}

// OnlineDevicesOut 是 GET /admin/devices/online 响应。
type OnlineDevicesOut struct {
	Count   int            `json:"count"`
	Devices []OnlineDevice `json:"devices"`
}

// OnlineDevices 返回当前用户在线窗口内未撤销的设备。
func (s *Service) OnlineDevices(ctx context.Context, userID string) (*OnlineDevicesOut, error) {
	threshold := s.now().Add(-s.onlineWindow())
	rows, err := s.st.ReadDB().QueryContext(ctx, `SELECT id, name, platform, last_seen_at FROM devices
		WHERE user_id = ? AND revoked_at IS NULL AND last_seen_at >= ?`,
		userID, store.FormatTime(threshold))
	if err != nil {
		return nil, s.internalErr("online devices", err)
	}
	defer func() { _ = rows.Close() }()
	devices := make([]OnlineDevice, 0)
	for rows.Next() {
		var id, name, platform, lastSeenRaw string
		if err := rows.Scan(&id, &name, &platform, &lastSeenRaw); err != nil {
			return nil, s.internalErr("scan online device", err)
		}
		lastSeen, err := store.ParseTime(lastSeenRaw)
		if err != nil {
			return nil, s.internalErr("parse device last_seen", err)
		}
		devices = append(devices, OnlineDevice{
			ID:         id,
			Name:       name,
			Platform:   platform,
			LastSeenAt: formatTime(lastSeen),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, s.internalErr("online devices rows", err)
	}
	return &OnlineDevicesOut{Count: len(devices), Devices: devices}, nil
}

// AdminDeviceOut 是 GET /admin/devices 的设备项（snake_case）。
type AdminDeviceOut struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Platform    string  `json:"platform"`
	AppVersion  *string `json:"app_version"`
	OSVersion   *string `json:"os_version"`
	DeviceModel *string `json:"device_model"`
	LastIP      *string `json:"last_ip"`
	CreatedAt   string  `json:"created_at"`
	LastSeenAt  string  `json:"last_seen_at"`
	IsOnline    bool    `json:"is_online"`
	UserID      string  `json:"user_id"`
	UserEmail   string  `json:"user_email"`
}

// DeviceListOut 是 GET /admin/devices 响应。
type DeviceListOut struct {
	Total int              `json:"total"`
	Items []AdminDeviceOut `json:"items"`
}

// DeviceListFilter 是设备列表查询参数。
type DeviceListFilter struct {
	Q                string
	UserID           string
	OnlineOnly       bool
	ActiveWithinDays int
	Limit            int
	Offset           int
}

// ListDevices 列设备；非 admin 只看自己的，admin 可按 user_id 过滤。
func (s *Service) ListDevices(ctx context.Context, callerID string, callerIsAdmin bool, f DeviceListFilter) (*DeviceListOut, error) {
	now := s.now()
	onlineThreshold := now.Add(-s.onlineWindow())
	conditions := []string{"d.revoked_at IS NULL"}
	args := []any{}
	if !callerIsAdmin {
		conditions = append(conditions, "d.user_id = ?")
		args = append(args, callerID)
	} else if f.UserID != "" {
		conditions = append(conditions, "d.user_id = ?")
		args = append(args, f.UserID)
	}
	if f.ActiveWithinDays > 0 {
		activeThreshold := now.AddDate(0, 0, -f.ActiveWithinDays)
		conditions = append(conditions, "d.last_seen_at >= ?")
		args = append(args, store.FormatTime(activeThreshold))
	}
	if f.OnlineOnly {
		conditions = append(conditions, "d.last_seen_at >= ?")
		args = append(args, store.FormatTime(onlineThreshold))
	}
	if strings.TrimSpace(f.Q) != "" {
		like := "%" + strings.TrimSpace(f.Q) + "%"
		conditions = append(conditions, `(LOWER(d.name) LIKE LOWER(?) OR LOWER(d.id) LIKE LOWER(?)
			OR LOWER(d.platform) LIKE LOWER(?) OR LOWER(u.email) LIKE LOWER(?))`)
		args = append(args, like, like, like, like)
	}
	where := " WHERE " + strings.Join(conditions, " AND ")
	db := s.st.ReadDB()
	var total int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices d JOIN users u ON u.id = d.user_id`+where, args...).Scan(&total); err != nil {
		return nil, s.internalErr("list devices total", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT d.id, d.name, d.platform, d.app_version, d.os_version,
		d.device_model, d.last_ip, d.created_at, d.last_seen_at, d.revoked_at, d.user_id, u.email
		FROM devices d JOIN users u ON u.id = d.user_id`+where+
		` ORDER BY d.last_seen_at DESC, d.created_at DESC LIMIT ? OFFSET ?`,
		append(append([]any(nil), args...), f.Limit, f.Offset)...)
	if err != nil {
		return nil, s.internalErr("list devices", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]AdminDeviceOut, 0)
	for rows.Next() {
		var (
			d                                          AdminDeviceOut
			appVersion, osVersion, deviceModel, lastIP *string
			createdRaw, lastSeenRaw                    string
			revokedRaw                                 *string
		)
		if err := rows.Scan(&d.ID, &d.Name, &d.Platform, &appVersion, &osVersion, &deviceModel,
			&lastIP, &createdRaw, &lastSeenRaw, &revokedRaw, &d.UserID, &d.UserEmail); err != nil {
			return nil, s.internalErr("scan device", err)
		}
		d.AppVersion, d.OSVersion, d.DeviceModel, d.LastIP = appVersion, osVersion, deviceModel, lastIP
		created, err := store.ParseTime(createdRaw)
		if err != nil {
			return nil, s.internalErr("parse device created_at", err)
		}
		lastSeen, err := store.ParseTime(lastSeenRaw)
		if err != nil {
			return nil, s.internalErr("parse device last_seen_at", err)
		}
		d.CreatedAt = formatTime(created)
		d.LastSeenAt = formatTime(lastSeen)
		d.IsOnline = !lastSeen.Before(onlineThreshold) && revokedRaw == nil
		items = append(items, d)
	}
	if err := rows.Err(); err != nil {
		return nil, s.internalErr("list devices rows", err)
	}
	return &DeviceListOut{Total: total, Items: items}, nil
}

// SyncErrorItem 是 GET /admin/sync/errors 的条目（camelCase）。
type SyncErrorItem struct {
	ID        int64  `json:"id"`
	Action    string `json:"action"`
	Metadata  any    `json:"metadata"`
	CreatedAt string `json:"createdAt"`
}

// SyncErrorsOut 是 GET /admin/sync/errors 响应。
type SyncErrorsOut struct {
	Count int             `json:"count"`
	Items []SyncErrorItem `json:"items"`
}

// SyncErrors 读取当前用户的 sync_error / sync_conflict 审计，按 id 倒序上限 200。
func (s *Service) SyncErrors(ctx context.Context, userID string) (*SyncErrorsOut, error) {
	rows, err := s.st.ListAuditLogsByUserActions(ctx, userID, []string{"sync_error", "sync_conflict"}, 200)
	if err != nil {
		return nil, s.internalErr("sync errors", err)
	}
	items := make([]SyncErrorItem, 0, len(rows))
	for _, row := range rows {
		var metadata any
		if err := pyjson.DecodeUseNumber([]byte(row.MetadataJSON), &metadata); err != nil {
			metadata = nil
		}
		items = append(items, SyncErrorItem{
			ID:        row.ID,
			Action:    row.Action,
			Metadata:  metadata,
			CreatedAt: formatTime(row.CreatedAt),
		})
	}
	return &SyncErrorsOut{Count: len(items), Items: items}, nil
}

// Health 返回库连通性与在线 WS 用户数；db 失败返回错误（由上层折叠 500）。
func (s *Service) Health(ctx context.Context, onlineWSUsers int) (map[string]any, error) {
	if err := s.st.Ping(ctx); err != nil {
		return nil, fmt.Errorf("数据库探活失败：%w", err)
	}
	return map[string]any{
		"status":          "ok",
		"db":              "connected",
		"online_ws_users": onlineWSUsers,
		"time":            formatTime(s.now()),
	}, nil
}

// LogsOut 是 GET /admin/logs 响应。
type LogsOut struct {
	Items     []loggingring.Entry `json:"items"`
	Capacity  int                 `json:"capacity"`
	LatestSeq int64               `json:"latest_seq"`
}

// Logs 从 ring buffer 读取日志；无 ring 时 capacity/latest_seq 为 0。
func (s *Service) Logs(q loggingring.Query) LogsOut {
	ring := s.ring
	if ring == nil {
		ring = loggingring.Get()
	}
	if ring == nil {
		return LogsOut{Items: []loggingring.Entry{}, Capacity: 0, LatestSeq: 0}
	}
	since := int64(0)
	if q.SinceSeq != nil {
		since = *q.SinceSeq
	}
	items := ring.Snapshot(q)
	latest := since
	if len(items) > 0 {
		latest = items[len(items)-1].Seq
	}
	return LogsOut{Items: items, Capacity: ring.Capacity(), LatestSeq: latest}
}

// DebugSnapshot 手拼 snake_case 结构，照上游 admin.py:1088-。
func (s *Service) DebugSnapshot(ctx context.Context, externalID string, recentChanges int) (map[string]any, error) {
	db := s.st.ReadDB()
	var ledgerID string
	err := db.QueryRowContext(ctx, `SELECT id FROM ledgers WHERE external_id = ?`, externalID).Scan(&ledgerID)
	if err != nil {
		if isNoRows(err) {
			return nil, httpError(404, "Ledger not found")
		}
		return nil, s.internalErr("debug snapshot ledger", err)
	}

	snapshotInfo := map[string]any{"exists": false}
	var (
		snapSeq     int64
		snapPayload string
		snapUpdated string
	)
	err = db.QueryRowContext(ctx, `SELECT seq, payload, updated_at FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger_snapshot'
		ORDER BY seq DESC LIMIT 1`, ledgerID).Scan(&snapSeq, &snapPayload, &snapUpdated)
	if err == nil {
		var payload any
		if pyjson.DecodeUseNumber([]byte(snapPayload), &payload) == nil {
			if asString, ok := payload.(string); ok {
				var parsed any
				if pyjson.DecodeUseNumber([]byte(asString), &parsed) == nil {
					payload = parsed
				}
			}
		} else {
			payload = nil
		}
		ordered, oerr := pyjson.DecodeOrdered([]byte(snapPayload))
		if oerr == nil {
			if asString, ok := ordered.(string); ok {
				if inner, err := pyjson.DecodeOrdered([]byte(asString)); err == nil {
					ordered = inner
				}
			}
		} else {
			ordered = nil
		}
		rawJSON := ""
		if ordered != nil && pyTruthy(ordered) {
			opts := pyjson.DefaultOptions()
			opts.EnsureASCII = false
			if raw, err := pyjson.Marshal(ordered, opts); err == nil {
				rawJSON = string(raw)
			}
		}
		contentSnapshot := map[string]any{}
		var metadata any
		if payloadMap, ok := payload.(map[string]any); ok {
			if content, ok := payloadMap["content"].(string); ok && strings.TrimSpace(content) != "" {
				var parsed any
				if pyjson.DecodeUseNumber([]byte(content), &parsed) == nil {
					if m, ok := parsed.(map[string]any); ok {
						contentSnapshot = m
					}
				}
			}
			metadata = payloadMap["metadata"]
		}
		var source any
		if metadataMap, ok := metadata.(map[string]any); ok {
			source = metadataMap["source"]
		}
		var updatedAt any
		if snapUpdated != "" {
			if parsed, err := store.ParseTime(snapUpdated); err == nil {
				updatedAt = formatTime(parsed)
			}
		}
		snapshotInfo = map[string]any{
			"exists":     true,
			"change_id":  snapSeq,
			"updated_at": updatedAt,
			"source":     source,
			"entity_counts": map[string]any{
				"accounts":   listLen(contentSnapshot["accounts"]),
				"categories": listLen(contentSnapshot["categories"]),
				"tags":       listLen(contentSnapshot["tags"]),
				"items":      listLen(contentSnapshot["items"]),
			},
			"raw_preview": truncateRunes(rawJSON, 500),
		}
	} else if !isNoRows(err) {
		return nil, s.internalErr("debug snapshot row", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT seq, entity_type, entity_sync_id, action, updated_at, updated_by_device_id
		FROM change_log WHERE ledger_id = ? ORDER BY seq DESC LIMIT ?`, ledgerID, recentChanges)
	if err != nil {
		return nil, s.internalErr("debug recent changes", err)
	}
	defer func() { _ = rows.Close() }()
	entityTypeCounts := map[string]int{}
	recent := make([]map[string]any, 0)
	for rows.Next() {
		var (
			seq                        int64
			entityType, syncID, action string
			updatedRaw                 string
			deviceID                   sql.NullString
		)
		if err := rows.Scan(&seq, &entityType, &syncID, &action, &updatedRaw, &deviceID); err != nil {
			return nil, s.internalErr("scan recent change", err)
		}
		entityTypeCounts[entityType] = entityTypeCounts[entityType] + 1
		var updatedAt any
		if parsed, err := store.ParseTime(updatedRaw); err == nil {
			updatedAt = formatTime(parsed)
		}
		var device any
		if deviceID.Valid {
			device = deviceID.String
		}
		recent = append(recent, map[string]any{
			"change_id":            seq,
			"entity_type":          entityType,
			"entity_sync_id":       syncID,
			"action":               action,
			"updated_at":           updatedAt,
			"updated_by_device_id": device,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, s.internalErr("debug recent rows", err)
	}
	return map[string]any{
		"ledger_id":          externalID,
		"ledger_internal_id": ledgerID,
		"snapshot":           snapshotInfo,
		"recent_changes": map[string]any{
			"count":                    len(recent),
			"entity_type_distribution": entityTypeCounts,
			"items":                    recent,
		},
	}, nil
}

func listLen(v any) int {
	if list, ok := v.([]any); ok {
		return len(list)
	}
	return 0
}

// pyTruthy 对齐上游 debug_snapshot 的 `if payload else ""`（空 dict/list/str/0 为假）。
func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		return pyjson.NumberTruthy(x)
	case []any:
		return len(x) > 0
	case pyjson.Object:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

var _ = httpx.FormatTime
