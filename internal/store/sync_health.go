package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// SyncDirectionPush 是设备向服务端推送变更的同步方向。
	SyncDirectionPush = "push"
	// SyncDirectionPull 是设备从服务端拉取变更的同步方向。
	SyncDirectionPull = "pull"

	// SyncFailureReasonChangesRejected 表示同步因变更被拒绝而失败。
	SyncFailureReasonChangesRejected = "changes_rejected"
	// SyncFailureReasonServerError 表示同步因服务端错误而失败。
	SyncFailureReasonServerError = "server_error"
)

// DeviceSyncFailure 是某台设备某个同步方向的连续失败计数。
// IncidentID 在一次失败连续期内保持不变；恢复成功后整行删除，下一次失败生成新 incident。
type DeviceSyncFailure struct {
	DeviceID     string
	DeviceName   string
	Direction    string
	IncidentID   string
	FailureCount int
	Reason       string
	FirstFailed  time.Time
	LastFailed   time.Time
}

// RecordDeviceSyncFailure 递增设备同步失败计数；首次失败生成新 IncidentID。
func (s *Store) RecordDeviceSyncFailure(ctx context.Context, deviceID, direction, reason string, now time.Time) error {
	stamp := FormatTime(now)
	_, err := s.db.ExecContext(ctx, `INSERT INTO device_sync_failures
		(device_id, direction, incident_id, failure_count, reason, first_failed_at, last_failed_at)
		VALUES (?, ?, ?, 1, ?, ?, ?)
		ON CONFLICT(device_id, direction) DO UPDATE SET
			failure_count = device_sync_failures.failure_count + 1,
			reason = excluded.reason,
			last_failed_at = excluded.last_failed_at`,
		deviceID, direction, uuid.NewString(), reason, stamp, stamp)
	if err != nil {
		return fmt.Errorf("记录设备同步失败：%w", err)
	}
	return nil
}

// ClearDeviceSyncFailure 在该设备该方向一次成功同步后清除失败连续期。
func (s *Store) ClearDeviceSyncFailure(ctx context.Context, deviceID, direction string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM device_sync_failures WHERE device_id = ? AND direction = ?`, deviceID, direction); err != nil {
		return fmt.Errorf("清除设备同步失败：%w", err)
	}
	return nil
}

// ListDeviceSyncFailures 返回某台设备的全部失败连续期（按方向排序）。
func (s *Store) ListDeviceSyncFailures(ctx context.Context, deviceID string) ([]DeviceSyncFailure, error) {
	rows, err := s.ReadDB().QueryContext(ctx, `SELECT device_id, direction, incident_id,
		failure_count, reason, first_failed_at, last_failed_at
		FROM device_sync_failures WHERE device_id = ? ORDER BY direction`, deviceID)
	if err != nil {
		return nil, fmt.Errorf("读取设备同步失败：%w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanDeviceSyncFailures(rows, false)
}

// ListActiveDeviceSyncFailures 返回用户未撤销设备中达到阈值的失败连续期。
// 顺序对齐上游通知聚合：设备 ID 升序、同设备按 direction 升序。
func (s *Store) ListActiveDeviceSyncFailures(ctx context.Context, userID string, minCount int) ([]DeviceSyncFailure, error) {
	rows, err := s.ReadDB().QueryContext(ctx, `SELECT f.device_id, d.name, f.direction, f.incident_id,
		f.failure_count, f.reason, f.first_failed_at, f.last_failed_at
		FROM device_sync_failures f JOIN devices d ON d.id = f.device_id
		WHERE d.user_id = ? AND d.revoked_at IS NULL AND f.failure_count >= ?
		ORDER BY d.id ASC, f.direction ASC`, userID, minCount)
	if err != nil {
		return nil, fmt.Errorf("读取待通知同步失败：%w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanDeviceSyncFailures(rows, true)
}

func scanDeviceSyncFailures(rows *sql.Rows, withDevice bool) ([]DeviceSyncFailure, error) {
	out := make([]DeviceSyncFailure, 0)
	for rows.Next() {
		var (
			f           DeviceSyncFailure
			first, last string
		)
		var err error
		if withDevice {
			err = rows.Scan(&f.DeviceID, &f.DeviceName, &f.Direction, &f.IncidentID,
				&f.FailureCount, &f.Reason, &first, &last)
		} else {
			err = rows.Scan(&f.DeviceID, &f.Direction, &f.IncidentID,
				&f.FailureCount, &f.Reason, &first, &last)
		}
		if err != nil {
			return nil, fmt.Errorf("扫描设备同步失败：%w", err)
		}
		f.FirstFailed, err = ParseTime(first)
		if err != nil {
			return nil, fmt.Errorf("解析设备同步首次失败时间：%w", err)
		}
		f.LastFailed, err = ParseTime(last)
		if err != nil {
			return nil, fmt.Errorf("解析设备同步最近失败时间：%w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历设备同步失败：%w", err)
	}
	return out, nil
}

// NotificationReceipts 查询用户在这些通知回执键上的已读记录；按 500 个键分块。
func (s *Store) NotificationReceipts(ctx context.Context, userID string, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	for start := 0; start < len(keys); start += 500 {
		end := min(start+500, len(keys))
		chunk := keys[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, userID)
		for _, k := range chunk {
			args = append(args, k)
		}
		rows, err := s.ReadDB().QueryContext(ctx, `SELECT notification_id FROM user_notification_reads
			WHERE user_id = ? AND notification_id IN (`+strings.TrimSuffix(placeholders, ",")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("读取通知回执：%w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("扫描通知回执：%w", err)
			}
			out[id] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("遍历通知回执：%w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

// InsertNotificationReceipts 在给定事务里插入已读回执；已存在的键忽略。
func InsertNotificationReceipts(ctx context.Context, tx *sql.Tx, userID string, keys []string) error {
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_notification_reads(user_id, notification_id)
			VALUES (?, ?) ON CONFLICT(user_id, notification_id) DO NOTHING`, userID, key); err != nil {
			return fmt.Errorf("写入通知回执：%w", err)
		}
	}
	return nil
}
