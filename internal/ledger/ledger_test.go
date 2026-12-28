package ledger

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func ledgerTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st
}

func seedLedgerOwner(t *testing.T, st *store.Store, now time.Time) (ledgerID, userID string) {
	t.Helper()
	userID = "user-owner"
	ledgerID = "ledger-1"
	err := st.WithTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(),
			`INSERT INTO users(id, email, password_hash, is_admin, is_enabled, created_at) VALUES (?, ?, ?, 0, 1, ?)`,
			userID, "owner@example.com", "hash", store.FormatTime(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(context.Background(),
			`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at) VALUES (?, ?, ?, ?, ?, 1, ?)`,
			ledgerID, userID, "L1", "Main", "CNY", store.FormatTime(now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(context.Background(),
			`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, ?, 'owner', ?)`,
			ledgerID, userID, store.FormatTime(now))
		return err
	})
	if err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	return ledgerID, userID
}

func TestGenerateInviteCodeAlphabetAndNormalize(t *testing.T) {
	// 字符表必须与上游逐字一致、长度 32、字符唯一且不含易混淆 O/0/I/1。
	const wantAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	if InviteCodeAlphabet != wantAlphabet {
		t.Fatalf("InviteCodeAlphabet = %q want %q", InviteCodeAlphabet, wantAlphabet)
	}
	if len(InviteCodeAlphabet) != 32 {
		t.Fatalf("InviteCodeAlphabet len = %d want 32", len(InviteCodeAlphabet))
	}
	seenChars := map[rune]bool{}
	for _, r := range InviteCodeAlphabet {
		if seenChars[r] {
			t.Fatalf("InviteCodeAlphabet contains duplicate %q", r)
		}
		seenChars[r] = true
		if strings.ContainsRune("O0I1", r) {
			t.Fatalf("InviteCodeAlphabet contains confusing rune %q", r)
		}
	}
	seen := map[string]bool{}
	for range 200 {
		code := GenerateInviteCode()
		if len(code) != InviteCodeLength {
			t.Fatalf("code length = %d (%q)", len(code), code)
		}
		for _, r := range code {
			if !strings.ContainsRune(InviteCodeAlphabet, r) {
				t.Fatalf("code %q contains invalid rune %q", code, r)
			}
			if strings.ContainsRune("O0I1", r) {
				t.Fatalf("code %q contains confusing rune %q", code, r)
			}
		}
		seen[code] = true
	}
	if len(seen) < 100 {
		t.Fatalf("codes not random enough: %d unique of 200", len(seen))
	}
	if got := NormalizeInviteCode("  ab-c 123 "); got != "ABC123" {
		t.Fatalf("normalize = %q", got)
	}
	if got := NormalizeInviteCode("abc-123"); got != "ABC123" {
		t.Fatalf("normalize dash = %q", got)
	}
	if got := FormatInviteCode("ABC123"); got != "ABC 123" {
		t.Fatalf("format = %q", got)
	}
	if got := FormatInviteCode("ABC"); got != "ABC" {
		t.Fatalf("format short = %q", got)
	}
	svc := New(nil, Options{ShareOrigin: "https://example.test/"})
	if got := svc.shareURL("ABC123"); got != "https://example.test/invite/ABC123" {
		t.Fatalf("share url = %q", got)
	}
	svc = New(nil, Options{})
	if got := svc.shareURL("ABC123"); got != "https://count.beejz.com/invite/ABC123" {
		t.Fatalf("default share url = %q", got)
	}
}

func TestCreateInviteCollisionRetriesAnd503(t *testing.T) {
	st := ledgerTestStore(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ledgerID, userID := seedLedgerOwner(t, st, now)
	err := st.WithTx(context.Background(), func(tx *sql.Tx) error {
		return store.InsertSharedLedgerInviteTx(context.Background(), tx, &store.SharedLedgerInvite{
			Code: "AAAAAA", LedgerID: ledgerID, InvitedBy: userID, TargetRole: RoleEditor,
			ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	svc := New(st, Options{
		Now: func() time.Time { return now },
		CodeGenerator: func() string {
			calls++
			if calls == 1 {
				return "AAAAAA"
			}
			return "BBBBBB"
		},
	})
	created, err := svc.CreateInvite(context.Background(), userID, "L1", CreateInviteInput{Role: RoleEditor, ExpiresInHours: 24})
	if err != nil {
		t.Fatalf("create invite after one collision: %v", err)
	}
	if calls != 2 || created.Code != "BBBBBB" || created.FormattedCode != "BBB BBB" ||
		created.ExpiresAt != "2026-01-03T03:04:05+00:00" || created.CreatedAt != "2026-01-02T03:04:05+00:00" {
		t.Fatalf("created = %+v calls=%d", created, calls)
	}

	always := New(st, Options{
		Now:           func() time.Time { return now },
		CodeGenerator: func() string { return "AAAAAA" },
	})
	_, err = always.CreateInvite(context.Background(), userID, "L1", CreateInviteInput{Role: RoleEditor, ExpiresInHours: 24})
	var lerr *Error
	if !errors.As(err, &lerr) || lerr.Status != http.StatusServiceUnavailable ||
		lerr.Message != "Failed to allocate unique invite code; please retry" {
		t.Fatalf("collision error = %v", err)
	}
}

func TestCreateInviteActiveLimitAndMemberLimit(t *testing.T) {
	st := ledgerTestStore(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ledgerID, userID := seedLedgerOwner(t, st, now)
	counter := 0
	svc := New(st, Options{
		Now: func() time.Time { return now },
		CodeGenerator: func() string {
			counter++
			alphabet := InviteCodeAlphabet
			h := counter % len(alphabet)
			return string([]byte{
				alphabet[h], alphabet[(h+1)%len(alphabet)], alphabet[(h+2)%len(alphabet)],
				alphabet[(h+3)%len(alphabet)], alphabet[(h+4)%len(alphabet)], alphabet[(h+5)%len(alphabet)],
			})
		},
	})
	for i := range MaxActiveInvitesPerLedger {
		if _, err := svc.CreateInvite(context.Background(), userID, "L1", CreateInviteInput{Role: RoleEditor, ExpiresInHours: 24}); err != nil {
			t.Fatalf("create invite %d: %v", i, err)
		}
	}
	_, err := svc.CreateInvite(context.Background(), userID, "L1", CreateInviteInput{Role: RoleEditor, ExpiresInHours: 24})
	var lerr *Error
	if !errors.As(err, &lerr) || lerr.Status != http.StatusConflict || lerr.Message != "Too many active invites for this ledger" {
		t.Fatalf("active limit error = %v", err)
	}

	// 第 6 个成员触发 5 人上限（含 owner）：直接补 4 个成员行。
	err = st.WithTx(context.Background(), func(tx *sql.Tx) error {
		for i := 2; i <= 5; i++ {
			uid := "user-" + string(rune('0'+i))
			if _, err := tx.ExecContext(context.Background(),
				`INSERT INTO users(id, email, password_hash, is_admin, is_enabled, created_at) VALUES (?, ?, ?, 0, 1, ?)`,
				uid, uid+"@example.com", "hash", store.FormatTime(now)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(context.Background(),
				`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, ?, 'editor', ?)`,
				ledgerID, uid, store.FormatTime(now)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(context.Background(),
			`INSERT INTO users(id, email, password_hash, is_admin, is_enabled, created_at) VALUES ('user-6', 'user-6@example.com', 'hash', 0, 1, ?)`,
			store.FormatTime(now)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// 让唯一活跃邀请的 target_role 保持 editor，并给新用户一个可用邀请。
	code := ""
	err = st.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(),
			`SELECT code FROM ledger_invites WHERE ledger_id = ? AND used_at IS NULL AND expires_at > ? LIMIT 1`,
			ledgerID, store.FormatTime(now)).Scan(&code)
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.AcceptInvite(context.Background(), "user-6", "127.0.0.1", code)
	if !errors.As(err, &lerr) || lerr.Status != http.StatusConflict ||
		lerr.Message != "Ledger has reached the 5-member limit" {
		t.Fatalf("member limit error = %v", err)
	}
}

func TestUpdateMemberRoleUnsupportedRole400And404(t *testing.T) {
	st := ledgerTestStore(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ledgerID, userID := seedLedgerOwner(t, st, now)
	err := st.WithTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(),
			`INSERT INTO users(id, email, password_hash, is_admin, is_enabled, created_at) VALUES ('user-2', 'u2@example.com', 'hash', 0, 1, ?)`,
			store.FormatTime(now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(context.Background(),
			`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, 'user-2', 'editor', ?)`,
			ledgerID, store.FormatTime(now))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, Options{Now: func() time.Time { return now }})
	_, err = svc.UpdateMemberRole(context.Background(), userID, "L1", "user-2", "viewer")
	var lerr *Error
	if !errors.As(err, &lerr) || lerr.Status != http.StatusBadRequest || lerr.Message != "Unsupported role: viewer" {
		t.Fatalf("unsupported role error = %v", err)
	}
	_, err = svc.UpdateMemberRole(context.Background(), userID, "L1", userID, RoleEditor)
	if !errors.As(err, &lerr) || lerr.Status != http.StatusConflict ||
		lerr.Message != "Owner cannot change own role; use transfer endpoint" {
		t.Fatalf("self role error = %v", err)
	}
	_, err = svc.UpdateMemberRole(context.Background(), userID, "L1", "ghost", RoleEditor)
	if !errors.As(err, &lerr) || lerr.Status != http.StatusNotFound || lerr.Message != "Member not found" {
		t.Fatalf("missing member error = %v", err)
	}
	updated, err := svc.UpdateMemberRole(context.Background(), userID, "L1", "user-2", RoleEditor)
	if err != nil {
		t.Fatalf("update role: %v", err)
	}
	if updated.Member.Role != RoleEditor || updated.Member.UserID != "user-2" || updated.Member.IsSelf {
		t.Fatalf("updated member = %+v", updated)
	}
}

func TestPreviewDisplayNameFallbacks(t *testing.T) {
	st := ledgerTestStore(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ledgerID, userID := seedLedgerOwner(t, st, now)
	err := st.WithTx(context.Background(), func(tx *sql.Tx) error {
		return store.InsertSharedLedgerInviteTx(context.Background(), tx, &store.SharedLedgerInvite{
			Code: "ABC234", LedgerID: ledgerID, InvitedBy: userID, TargetRole: RoleEditor,
			ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, Options{Now: func() time.Time { return now }})
	preview, err := svc.PreviewInvite(context.Background(), "user-6", "127.0.0.1", "abc-234")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Code != "ABC234" || preview.InvitedByDisplay != "owner" || preview.LedgerCurrency != "CNY" ||
		preview.ExpiresAt != "2026-01-02T04:04:05+00:00" {
		t.Fatalf("preview fallback = %+v", preview)
	}
}
