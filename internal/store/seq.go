package store

import (
	"context"
	"database/sql"
	"fmt"
)

// SeqChangeLog 是变更序号的计数器名。
const SeqChangeLog = "change_log"

// NextSeq 取下一个序号。调用方必须已经在写事务里。
//
// 不用 AUTOINCREMENT：它不保证无空洞，回滚还会跳号；而客户端的 cursor 依赖
// 严格单调递增——跳号会让落后的设备永久跳过那几条变更。
// 加一与读取压在同一条 UPSERT ... RETURNING 里，避免"先读后写"之间的竞态。
func NextSeq(ctx context.Context, tx *sql.Tx, name string) (int64, error) {
	var value int64
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO seq_counter(name, value) VALUES (?, 1)
		ON CONFLICT(name) DO UPDATE SET value = seq_counter.value + 1
		RETURNING value`, name).Scan(&value); err != nil {
		return 0, fmt.Errorf("取号 %s：%w", name, err)
	}
	return value, nil
}
