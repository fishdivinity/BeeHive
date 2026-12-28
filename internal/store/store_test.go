package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// openTestStore 在临时目录里建一个新库并跑迁移。
func openTestStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir()+"/beehive.db")
	if err != nil {
		t.Fatalf("打开数据库：%v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("关闭数据库：%v", err)
		}
	})
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	return s
}

//go:fix inline
func ledgerID(v string) *string { return new(v) }

// TestOpenAppliesPragmas 锁住三件会静默坏掉的事：WAL、外键、写锁等待。
func TestOpenAppliesPragmas(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	cases := []struct {
		pragma string
		want   string
	}{
		{"journal_mode", "wal"},
		{"foreign_keys", "1"},
		{"busy_timeout", "5000"},
		{"synchronous", "1"},
	}
	for _, c := range cases {
		var raw string
		if err := s.db.QueryRowContext(ctx, "PRAGMA "+c.pragma).Scan(&raw); err != nil {
			t.Fatalf("PRAGMA %s：%v", c.pragma, err)
		}
		if got := normalizePragma(raw); got != c.want {
			t.Fatalf("PRAGMA %s = %q，期望 %q", c.pragma, got, c.want)
		}
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("二次迁移应幂等：%v", err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("读迁移记录：%v", err)
	}
	if count != len(migrations) {
		t.Fatalf("迁移记录 %d 条，期望 %d 条", count, len(migrations))
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("读迁移版本：%v", err)
	}
	if version != SchemaVersion() {
		t.Fatalf("库里版本 %d，代码期望 %d", version, SchemaVersion())
	}
}

func TestAppendAllocatesStrictlyIncreasingSeq(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	var seqs []int64
	for range 3 {
		change := Change{
			Scope:             ScopeLedger,
			ScopeKey:          "ledger-A",
			LedgerID:          new("ledger-A"),
			UserID:            "user-1",
			EntityType:        "transaction",
			EntitySyncID:      "tx-1",
			Action:            ActionUpsert,
			Payload:           []byte(`{"amount":1}`),
			UpdatedAt:         time.Now(),
			UpdatedByDeviceID: new("device-1"),
		}
		if err := s.WithTx(ctx, func(tx *sql.Tx) error { return Append(ctx, tx, &change) }); err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		seqs = append(seqs, change.Seq)
	}
	if len(seqs) != 3 || seqs[0] != 1 || seqs[1] != 2 || seqs[2] != 3 {
		t.Fatalf("序号应为 1,2,3，实际 %v", seqs)
	}

	var max int64
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		max, err = MaxSeq(ctx, tx)
		return err
	}); err != nil {
		t.Fatalf("读最大序号：%v", err)
	}
	if max != 3 {
		t.Fatalf("最大序号应为 3，实际 %d", max)
	}
}

// TestSeqUniqueUnderConcurrency 是"cursor 只增不减"的地基：
// 任何两个并发写拿到同一个序号，客户端就会漏变更。
func TestSeqUniqueUnderConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := openTestStore(t)

	const writers = 32
	results := make([]int64, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			change := Change{
				Scope:             ScopeLedger,
				ScopeKey:          "ledger-A",
				UserID:            "user-1",
				EntityType:        "transaction",
				EntitySyncID:      "tx",
				Action:            ActionUpsert,
				Payload:           []byte(`{}`),
				UpdatedAt:         time.Now(),
				UpdatedByDeviceID: new("device"),
			}
			if err := s.WithTx(ctx, func(tx *sql.Tx) error { return Append(ctx, tx, &change) }); err != nil {
				t.Errorf("并发追加失败：%v", err)
				return
			}
			results[idx] = change.Seq
		}(i)
	}
	wg.Wait()

	sorted := append([]int64(nil), results...)
	slices.Sort(sorted)
	for i, seq := range sorted {
		if seq != int64(i+1) {
			t.Fatalf("序号集合应为 1..%d，第 %d 位是 %d（全量 %v）", writers, i+1, seq, sorted)
		}
	}
}

// TestExplicitSeqRaisesCounter 锁住 ETL 重放的安全阀：
// 重放给定序号后，自动取号必须从它之后继续，不能撞号。
func TestExplicitSeqRaisesCounter(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	replayed := Change{Seq: 100, Scope: ScopeLedger, ScopeKey: "ledger-A", UserID: "u",
		EntityType: "transaction", EntitySyncID: "tx", Action: ActionUpsert,
		Payload: []byte(`{}`), UpdatedAt: time.Now(), UpdatedByDeviceID: new("d")}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error { return Append(ctx, tx, &replayed) }); err != nil {
		t.Fatalf("重放失败：%v", err)
	}

	next := Change{Scope: ScopeLedger, ScopeKey: "ledger-A", UserID: "u",
		EntityType: "transaction", EntitySyncID: "tx2", Action: ActionUpsert,
		Payload: []byte(`{}`), UpdatedAt: time.Now(), UpdatedByDeviceID: new("d")}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error { return Append(ctx, tx, &next) }); err != nil {
		t.Fatalf("追加失败：%v", err)
	}
	if next.Seq != 101 {
		t.Fatalf("重放 100 之后应取 101，实际 %d", next.Seq)
	}
}

// TestCloseLeavesNoJournalFiles 锁住"关掉之后不留尾巴"：
// WAL 的 -wal/-shm 残留会让下一次启动以为还有一个写者在场，
// 备份也会把半截日志一起打包。
func TestCloseLeavesNoJournalFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := dir + "/beehive.db"

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("打开数据库：%v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("关闭数据库：%v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读数据目录：%v", err)
	}
	for _, entry := range entries {
		if entry.Name() != "beehive.db" {
			t.Fatalf("关闭后残留文件：%s", entry.Name())
		}
	}
}

func TestEntityRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	entity := Entity{
		ScopeKey:          "ledger-A",
		EntityType:        "transaction",
		SyncID:            "tx-1",
		Payload:           []byte(`{"amount":38}`),
		SourceSeq:         7,
		UpdatedAt:         now,
		UpdatedByDeviceID: "device-1",
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error { return UpsertEntity(ctx, tx, &entity) }); err != nil {
		t.Fatalf("写实体：%v", err)
	}

	got, err := GetEntity(ctx, s.db, "ledger-A", "transaction", "tx-1")
	if err != nil {
		t.Fatalf("读实体：%v", err)
	}
	if got == nil {
		t.Fatal("实体应存在")
	}
	if string(got.Payload) != `{"amount":38}` || got.SourceSeq != 7 || got.Deleted {
		t.Fatalf("读回的实体不对：%+v", got)
	}
	if !got.UpdatedAt.Equal(now) {
		t.Fatalf("时间往返不一致：%v", got.UpdatedAt)
	}

	// 软删必须落成 1，否则按 deleted = 0 的查询会静默漏行。
	entity.Deleted = true
	entity.SourceSeq = 9
	if err := s.WithTx(ctx, func(tx *sql.Tx) error { return UpsertEntity(ctx, tx, &entity) }); err != nil {
		t.Fatalf("覆盖实体：%v", err)
	}
	var deleted int
	if err := s.db.QueryRowContext(ctx,
		`SELECT deleted FROM entity WHERE scope_key=? AND entity_type=? AND sync_id=?`,
		"ledger-A", "transaction", "tx-1").Scan(&deleted); err != nil {
		t.Fatalf("读 deleted：%v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted 应落成 1，实际 %d", deleted)
	}

	missing, err := GetEntity(ctx, s.db, "ledger-A", "transaction", "nope")
	if err != nil {
		t.Fatalf("读不存在的实体：%v", err)
	}
	if missing != nil {
		t.Fatalf("不存在的实体应返回 nil，实际 %+v", missing)
	}
}

func TestWithTxRollsBack(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	boom := errors.New("boom")
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		change := Change{Scope: ScopeLedger, ScopeKey: "ledger-A", UserID: "u",
			EntityType: "transaction", EntitySyncID: "tx", Action: ActionUpsert,
			Payload: []byte(`{}`), UpdatedAt: time.Now(), UpdatedByDeviceID: new("d")}
		if err := Append(ctx, tx, &change); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("应原样返回业务错误，实际 %v", err)
	}

	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_log`).Scan(&count); err != nil {
		t.Fatalf("读变更数：%v", err)
	}
	if count != 0 {
		t.Fatalf("回滚后不应有变更，实际 %d 行", count)
	}
}

func TestTimeRoundTrip(t *testing.T) {
	original := time.Date(2026, 11, 30, 2, 3, 4, 500000000, time.UTC)
	raw := FormatTime(original)
	if raw != "2026-11-30 02:03:04.500000" {
		t.Fatalf("落盘格式不对：%q", raw)
	}
	back, err := ParseTime(raw)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !back.Equal(original) {
		t.Fatalf("往返不一致：%v", back)
	}
	if back.Location() != time.UTC {
		t.Fatalf("必须按 UTC 解释，实际 %v", back.Location())
	}
}

// TestMigrateRefusesNewerSchema 锁住降级闸：库比二进制新时必须拒绝启动，
// 而不是「尽力跑」——旧二进制不认识新列，继续跑会无声写坏结构。
func TestMigrateRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	future := SchemaVersion() + 1
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`,
		future, "future", FormatTime(time.Now())); err != nil {
		t.Fatalf("造一条未来迁移记录：%v", err)
	}

	err := s.Migrate(ctx)
	if err == nil {
		t.Fatal("库比二进制新时 Migrate 仍然成功")
	}
	if !strings.Contains(err.Error(), "拒绝启动") {
		t.Fatalf("错误信息不可操作：%v", err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(future)) {
		t.Fatalf("错误信息没有指出库的版本号：%v", err)
	}
}

//go:fix inline
func testStrPtr(v string) *string { return new(v) }
