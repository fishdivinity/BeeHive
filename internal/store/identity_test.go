package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func createAuthUser(t *testing.T, s *Store, id, email string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		return InsertUserTx(ctx, tx, &User{
			ID: id, Email: email, PasswordHash: "hash", IsEnabled: true, CreatedAt: now,
		})
	}); err != nil {
		t.Fatalf("创建用户 %s：%v", id, err)
	}
}

func TestUserRoundTripKeepsSecurityFields(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	secret := "encrypted-secret"
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		return InsertUserTx(ctx, tx, &User{
			ID: "u1", Email: "a@example.com", PasswordHash: "pbkdf2$hash", IsEnabled: true,
			IsAdmin: true, CreatedAt: now, TOTPSecretEncrypted: &secret,
			TOTPEnabled: true, TOTPEnabledAt: &now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.UserByEmail(ctx, "a@example.com")
	if err != nil || got == nil {
		t.Fatalf("读用户 = (%v, %v)", got, err)
	}
	if got.PasswordHash != "pbkdf2$hash" || !got.IsAdmin || !got.IsEnabled || !got.TOTPEnabled {
		t.Fatalf("安全字段没有往返：%+v", got)
	}
	if got.TOTPSecretEncrypted == nil || *got.TOTPSecretEncrypted != secret || got.TOTPEnabledAt == nil {
		t.Fatalf("2FA 字段没有往返：%+v", got)
	}
}

func TestDeviceIDCannotBeStolenByAnotherUser(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	createAuthUser(t, s, "u1", "one@example.com")
	createAuthUser(t, s, "u2", "two@example.com")
	now := time.Now().UTC()
	requested := "shared-browser"
	first, err := func() (*Device, error) {
		var d *Device
		err := s.WithTx(ctx, func(tx *sql.Tx) error {
			var e error
			d, e = UpsertDeviceTx(ctx, tx, "u1", UpsertDeviceInput{ID: &requested}, now)
			return e
		})
		return d, err
	}()
	if err != nil || first.ID != requested || first.UserID != "u1" {
		t.Fatalf("首台设备 = (%+v, %v)", first, err)
	}
	var second *Device
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var e error
		second, e = UpsertDeviceTx(ctx, tx, "u2", UpsertDeviceInput{ID: &requested}, now)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if second.ID == requested || second.UserID != "u2" {
		t.Fatalf("第二用户复用了别人设备 id：%+v", second)
	}
	var owner string
	if err := s.db.QueryRowContext(ctx, `SELECT user_id FROM devices WHERE id = ?`, requested).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "u1" {
		t.Fatalf("原设备被改归属：%s", owner)
	}
}

func TestRefreshTokenRotationAndDeviceRevocation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	createAuthUser(t, s, "u1", "one@example.com")
	now := time.Now().UTC()
	var deviceID string
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		d, err := UpsertDeviceTx(ctx, tx, "u1", UpsertDeviceInput{}, now)
		if err != nil {
			return err
		}
		deviceID = d.ID
		return InsertRefreshTokenTx(ctx, tx, &RefreshToken{
			ID: "rt1", UserID: "u1", DeviceID: &deviceID, TokenHash: "h1",
			ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		rt, err := ActiveRefreshTokenTx(ctx, tx, "h1", "u1", now)
		if err != nil || rt == nil {
			t.Fatalf("活跃刷新令牌 = (%v, %v)", rt, err)
		}
		if n, err := RevokeRefreshTokenByHashTx(ctx, tx, "u1", "h1", now); err != nil || !n {
			t.Fatalf("撤销刷新令牌 = (%v, %v)", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		rt, err := ActiveRefreshTokenTx(ctx, tx, "h1", "u1", now)
		if err != nil || rt != nil {
			t.Fatalf("已撤销令牌仍活跃 = (%v, %v)", rt, err)
		}
		ok, err := RevokeDeviceTx(ctx, tx, "u1", deviceID, now)
		if err != nil || !ok {
			t.Fatalf("撤销设备 = (%v, %v)", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
