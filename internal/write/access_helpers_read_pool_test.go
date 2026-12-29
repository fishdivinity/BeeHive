package write

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// TestAccessHelpersUseReadPoolWhileWriteHeld 证明三个共享只读 helper 不占用唯一写连接：
// 写事务持锁未提交时仍能读出成员、共享资源接收者与用户实体投影。
func TestAccessHelpersUseReadPoolWhileWriteHeld(t *testing.T) {
	env := newTestEnv(t)
	ctx := env.ctx
	if err := env.st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, ?, 'editor', ?)`,
			testLedgerI, testUser2, store.FormatTime(env.now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, currency) VALUES (?, 'acc-1', 'Cash', 'cash', 'CNY')`,
			testUser1)
		return err
	}); err != nil {
		t.Fatalf("seed shared resources: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	writeDone := make(chan error, 1)
	var once sync.Once
	releaseWrite := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseWrite)
	go func() {
		writeDone <- env.st.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET email = email WHERE id = ?`, testUser1); err != nil {
				return err
			}
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case <-started:
	case err := <-writeDone:
		t.Fatalf("write transaction ended before reads: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("write transaction did not start")
	}

	callCtx := func(t *testing.T) context.Context {
		t.Helper()
		c, cancel := context.WithTimeout(ctx, time.Second)
		t.Cleanup(cancel)
		return c
	}

	t.Run("LedgerMemberUserIDs", func(t *testing.T) {
		ids, err := env.eng.LedgerMemberUserIDs(callCtx(t), testUser1, testLedger)
		if err != nil {
			t.Fatalf("LedgerMemberUserIDs while write held: %v", err)
		}
		got := map[string]bool{}
		for _, id := range ids {
			got[id] = true
		}
		if len(ids) != 2 || !got[testUser1] || !got[testUser2] {
			t.Fatalf("member ids = %v", ids)
		}
	})

	t.Run("SharedResourceRecipients", func(t *testing.T) {
		recipients, err := env.eng.SharedResourceRecipients(callCtx(t), testUser1)
		if err != nil {
			t.Fatalf("SharedResourceRecipients while write held: %v", err)
		}
		if len(recipients) != 1 || recipients[0].LedgerExternalID != testLedger || recipients[0].UserID != testUser2 {
			t.Fatalf("recipients = %+v", recipients)
		}
	})

	t.Run("UserEntityPayload", func(t *testing.T) {
		row, err := env.eng.UserEntityPayload(callCtx(t), testUser1, "account", "acc-1")
		if err != nil {
			t.Fatalf("UserEntityPayload while write held: %v", err)
		}
		if row == nil || row["name"] != "Cash" {
			t.Fatalf("entity payload = %+v", row)
		}
	})

	releaseWrite()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write transaction failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("write transaction did not finish after release")
	}
}
