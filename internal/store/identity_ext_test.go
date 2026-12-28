package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestRecoveryCodeCASOnlyConsumesOnce(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	createAuthUser(t, s, "u1", "cas@example.com")
	now := time.Now().UTC()

	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		return ReplaceRecoveryCodesTx(ctx, tx, "u1", []string{"h1", "h2"}, now)
	}); err != nil {
		t.Fatalf("写恢复码：%v", err)
	}

	var codeID int64
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := ListUnusedRecoveryCodesTx(ctx, tx, "u1")
		if err != nil {
			return err
		}
		if len(rows) != 2 {
			t.Fatalf("未使用恢复码数量 = %d，期望 2", len(rows))
		}
		codeID = rows[0].ID
		ok, err := MarkRecoveryCodeUsedTx(ctx, tx, codeID, now)
		if err != nil || !ok {
			t.Fatalf("首次 CAS 消费 = (%v, %v)，期望 true", ok, err)
		}
		// 同事务内第二次 CAS 必须为 false，且不能把已用行改回/覆盖。
		ok, err = MarkRecoveryCodeUsedTx(ctx, tx, codeID, now.Add(time.Second))
		if err != nil || ok {
			t.Fatalf("二次 CAS 消费 = (%v, %v)，期望 false", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("事务：%v", err)
	}

	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := ListUnusedRecoveryCodesTx(ctx, tx, "u1")
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].ID == codeID {
			t.Fatalf("消费后未使用恢复码 = %+v", rows)
		}
		ok, err := MarkRecoveryCodeUsedTx(ctx, tx, codeID, now)
		if err != nil || ok {
			t.Fatalf("已消费恢复码再次 CAS = (%v, %v)，期望 false", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("校验事务：%v", err)
	}
}
