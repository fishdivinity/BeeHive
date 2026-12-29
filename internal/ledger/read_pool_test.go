package ledger

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func seedSharedReadFixtures(t *testing.T, st *store.Store, now time.Time) (ledgerID, ownerID, inviteCode string) {
	t.Helper()
	ledgerID, ownerID = seedLedgerOwner(t, st, now)
	inviteCode = "ABC234"
	ctx := context.Background()
	err := st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users(id, email, password_hash, is_admin, is_enabled, created_at) VALUES ('user-editor', 'editor@example.com', 'hash', 0, 1, ?)`,
			store.FormatTime(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, 'user-editor', 'editor', ?)`,
			ledgerID, store.FormatTime(now.Add(time.Minute))); err != nil {
			return err
		}
		if err := store.InsertSharedLedgerInviteTx(ctx, tx, &store.SharedLedgerInvite{
			Code: inviteCode, LedgerID: ledgerID, InvitedBy: ownerID, TargetRole: RoleEditor,
			ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_category_projection(user_id, sync_id, name, kind) VALUES (?, 'cat-1', 'Food', 'expense')`,
			ownerID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, currency, initial_balance) VALUES (?, 'acct-1', 'Cash', 'cash', 'CNY', 100)`,
			ownerID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_tag_projection(user_id, sync_id, name) VALUES (?, 'tag-1', 'food')`,
			ownerID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed shared read fixtures: %v", err)
	}
	return ledgerID, ownerID, inviteCode
}

func wantLedgerNotFound(t *testing.T, err error) {
	t.Helper()
	var lerr *Error
	if !errors.As(err, &lerr) || lerr.Status != http.StatusNotFound || lerr.Message != "Ledger not found" {
		t.Fatalf("error = %v, want 404 Ledger not found", err)
	}
}

// holdWriteTx 占用唯一的写连接，直到返回的 release 被调用。
func holdWriteTx(t *testing.T, st *store.Store, ledgerID string) (release func(), done <-chan error) {
	t.Helper()
	started := make(chan struct{})
	releaseCh := make(chan struct{})
	doneCh := make(chan error, 1)
	var once sync.Once
	release = func() { once.Do(func() { close(releaseCh) }) }
	t.Cleanup(release)
	go func() {
		doneCh <- st.WithTx(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(context.Background(), `UPDATE ledgers SET name = name WHERE id = ?`, ledgerID); err != nil {
				return err
			}
			close(started)
			<-releaseCh
			return nil
		})
	}()
	select {
	case <-started:
	case err := <-doneCh:
		t.Fatalf("write transaction ended before reads: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("write transaction did not start")
	}
	return release, doneCh
}

// TestSharedReadEndpointsUseReadPoolWhileWriteHeld 证明五个共享只读接口不依赖唯一写连接：
// 写事务持锁未提交时，它们仍能在读连接池完成；权限错误也保持一致。
func TestSharedReadEndpointsUseReadPoolWhileWriteHeld(t *testing.T) {
	st := ledgerTestStore(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	ledgerID, ownerID, inviteCode := seedSharedReadFixtures(t, st, now)
	svc := New(st, Options{Now: func() time.Time { return now }})

	release, writeDone := holdWriteTx(t, st, ledgerID)

	readCtx := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		t.Cleanup(cancel)
		return ctx
	}

	t.Run("ListInvites", func(t *testing.T) {
		items, err := svc.ListInvites(readCtx(t), ownerID, "L1")
		if err != nil {
			t.Fatalf("ListInvites while write held: %v", err)
		}
		if len(items) != 1 || items[0].Code != inviteCode || items[0].FormattedCode != "ABC 234" {
			t.Fatalf("invites = %+v", items)
		}
	})

	t.Run("PreviewInvite", func(t *testing.T) {
		preview, err := svc.PreviewInvite(readCtx(t), "user-editor", "127.0.0.1", inviteCode)
		if err != nil {
			t.Fatalf("PreviewInvite while write held: %v", err)
		}
		if preview == nil || preview.Code != inviteCode || preview.LedgerExternalID != "L1" ||
			preview.LedgerName == nil || *preview.LedgerName != "Main" || preview.LedgerCurrency != "CNY" ||
			preview.InvitedByDisplay != "owner" || preview.TargetRole != RoleEditor {
			t.Fatalf("preview = %+v", preview)
		}
	})

	t.Run("ListMembers", func(t *testing.T) {
		members, err := svc.ListMembers(readCtx(t), ownerID, "L1")
		if err != nil {
			t.Fatalf("ListMembers while write held: %v", err)
		}
		if len(members) != 2 || members[0].UserID != ownerID || members[0].Role != RoleOwner ||
			members[0].Email != "owner@example.com" || members[1].UserID != "user-editor" || members[1].Role != RoleEditor {
			t.Fatalf("members = %+v", members)
		}
	})

	t.Run("SharedResources", func(t *testing.T) {
		res, err := svc.SharedResources(readCtx(t), "user-editor", "L1")
		if err != nil {
			t.Fatalf("SharedResources while write held: %v", err)
		}
		if res == nil || res.OwnerUserID != ownerID || len(res.Categories) != 1 || len(res.Accounts) != 1 || len(res.Tags) != 1 {
			t.Fatalf("resources = %+v", res)
		}
		if res.Accounts[0].InitialBalance == nil || *res.Accounts[0].InitialBalance != 0 {
			t.Fatalf("non-owner initial_balance = %+v", res.Accounts[0].InitialBalance)
		}
	})

	t.Run("MemberStats", func(t *testing.T) {
		out, err := svc.MemberStats(readCtx(t), ownerID, "L1", StatsFilter{Scope: "month", Period: new("2026-06")})
		if err != nil {
			t.Fatalf("MemberStats while write held: %v", err)
		}
		if out == nil || out.LedgerID != "L1" || out.LedgerCurrency != "CNY" || len(out.Items) != 2 ||
			out.StartAt == nil || out.EndAt == nil {
			t.Fatalf("member stats = %+v", out)
		}
	})

	t.Run("Permissions", func(t *testing.T) {
		// 非 owner 的成员不能列出/撤销邀请；非成员访问这些共享接口仍是 404。
		if _, err := svc.ListInvites(readCtx(t), "user-editor", "L1"); err == nil {
			t.Fatal("editor ListInvites should fail")
		} else {
			wantLedgerNotFound(t, err)
		}
		if _, err := svc.ListMembers(readCtx(t), "outsider", "L1"); err == nil {
			t.Fatal("outsider ListMembers should fail")
		} else {
			wantLedgerNotFound(t, err)
		}
		if _, err := svc.SharedResources(readCtx(t), "outsider", "L1"); err == nil {
			t.Fatal("outsider SharedResources should fail")
		} else {
			wantLedgerNotFound(t, err)
		}
		if _, err := svc.MemberStats(readCtx(t), "outsider", "L1", StatsFilter{}); err == nil {
			t.Fatal("outsider MemberStats should fail")
		} else {
			wantLedgerNotFound(t, err)
		}
	})

	release()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write transaction failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("write transaction did not finish after release")
	}
}
