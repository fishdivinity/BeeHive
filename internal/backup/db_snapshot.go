package backup

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/fishdivinity/beehive/internal/store"
)

// DefaultExcludedTables 是 DB 快照默认排除的运维类表（保留 schema，只清数据）。
// PAT 表要保留；用户数据与备份配置表保留。
var DefaultExcludedTables = []string{
	"backup_runs",
	"backup_run_targets",
	"sync_push_idempotency",
	"ws_relay_frames",
	"audit_logs",
	"refresh_tokens",
	"mcp_call_logs",
	"etl_run",
	"etl_progress",
}

// VacuumInto 用 `VACUUM INTO` 生成一致性单文件快照，再清空排除表的数据并保留 schema。
func VacuumInto(ctx context.Context, st *store.Store, targetPath string) (retErr error) {
	if st == nil {
		return fmt.Errorf("missing store")
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	safe := strings.ReplaceAll(targetPath, "'", "''")
	// VACUUM INTO 在同一 WAL 快照上读取正式库并写目标文件。它需要一个
	// 不带 query_only 的只读连接，单独打开后不占唯一写连接，期间写入仍可继续。
	snapshotDB, err := st.OpenReadOnlySnapshot(ctx)
	if err != nil {
		return fmt.Errorf("打开快照连接：%w", err)
	}
	defer func() {
		if err := snapshotDB.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("关闭快照连接：%w", err)
		}
	}()
	if _, err := snapshotDB.ExecContext(ctx, "VACUUM INTO '"+safe+"'"); err != nil {
		return fmt.Errorf("VACUUM INTO: %w", err)
	}
	if _, err := os.Stat(targetPath); err != nil {
		return fmt.Errorf("VACUUM INTO did not produce file: %w", err)
	}
	if len(DefaultExcludedTables) == 0 {
		return nil
	}
	copyDB, err := sql.Open("sqlite", targetPath)
	if err != nil {
		return err
	}
	defer func() {
		if err := copyDB.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("关闭快照副本：%w", err)
		}
	}()
	// 找出实际存在的表，避免 DELETE 不存在的表（老库/未迁移表）。
	rows, err := copyDB.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, table := range DefaultExcludedTables {
		if !existing[table] {
			continue
		}
		if _, err := copyDB.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			return fmt.Errorf("clear excluded table %s: %w", table, err)
		}
	}
	if _, err := copyDB.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("vacuum after clear: %w", err)
	}
	return nil
}
