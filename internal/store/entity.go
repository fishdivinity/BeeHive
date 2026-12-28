package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Entity 是一个实体的当前状态。
//
// payload 与对应 change_log 行的 payload 同构；deleted 表示软删，
// 软删行必须保留：落后的设备要靠它追上最新状态，删掉就等于让对方永远看到旧数据。
//
// UpdatedByDeviceID 在 schema v10 可为空（服务端 restore 无设备）；空串写入
// NULL，读出 NULL 时保留空串。entity 目前只是 change_log 最新事件的镜像，
// 同步读写不依赖它。
type Entity struct {
	ScopeKey          string
	EntityType        string
	SyncID            string
	Payload           []byte
	Deleted           bool
	SourceSeq         int64
	UpdatedAt         time.Time
	UpdatedByDeviceID string
}

// UpsertEntity 写入或覆盖实体状态。
//
// deleted 落成 0/1：SQLite 没有布尔类型，写 true/false 会变成字符串，
// 之后所有按 deleted = 0 的查询都会静默漏行。
func UpsertEntity(ctx context.Context, tx *sql.Tx, e *Entity) error {
	deleted := 0
	if e.Deleted {
		deleted = 1
	}
	var device any
	if e.UpdatedByDeviceID != "" {
		device = e.UpdatedByDeviceID
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO entity(scope_key, entity_type, sync_id, payload, deleted,
			source_seq, updated_at, updated_by_device_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(scope_key, entity_type, sync_id) DO UPDATE SET
			payload              = excluded.payload,
			deleted              = excluded.deleted,
			source_seq           = excluded.source_seq,
			updated_at           = excluded.updated_at,
			updated_by_device_id = excluded.updated_by_device_id`,
		e.ScopeKey, e.EntityType, e.SyncID, string(e.Payload), deleted,
		e.SourceSeq, FormatTime(e.UpdatedAt), device); err != nil {
		return fmt.Errorf("写实体 %s/%s/%s：%w", e.ScopeKey, e.EntityType, e.SyncID, err)
	}
	return nil
}

// GetEntity 读实体状态；不存在时返回 (nil, nil)。
func GetEntity(ctx context.Context, q queryer, scopeKey, entityType, syncID string) (*Entity, error) {
	var (
		payload   string
		updatedAt string
		deleted   int
		device    sql.NullString
		entity    Entity
	)
	err := q.QueryRowContext(ctx, `
		SELECT payload, deleted, source_seq, updated_at, updated_by_device_id
		FROM entity
		WHERE scope_key = ? AND entity_type = ? AND sync_id = ?`,
		scopeKey, entityType, syncID).Scan(
		&payload, &deleted, &entity.SourceSeq, &updatedAt, &device)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读实体 %s/%s/%s：%w", scopeKey, entityType, syncID, err)
	}
	updated, err := ParseTime(updatedAt)
	if err != nil {
		return nil, fmt.Errorf("解析实体时间：%w", err)
	}
	entity.ScopeKey = scopeKey
	entity.EntityType = entityType
	entity.SyncID = syncID
	entity.Payload = []byte(payload)
	entity.Deleted = deleted != 0
	entity.UpdatedAt = updated
	if device.Valid {
		entity.UpdatedByDeviceID = device.String
	}
	return &entity, nil
}
