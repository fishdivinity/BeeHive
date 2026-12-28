package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestMCPWriteOperationCRUDAndIdempotency(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedMCPFixture(t, s)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	op := &MCPWriteOperation{
		ID: "op-1", UserID: "u1", LedgerID: "l1", RequestKey: "key-1", RequestHash: "hash-1",
		Kind: "create_transaction", Status: "pending", PlanJSON: `[{"step":1}]`,
		ResultsJSON: `[]`, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, inserted, err := InsertMCPWriteOperationIfAbsentTx(ctx, tx, op)
		if err != nil || !inserted {
			t.Fatalf("first insert: inserted=%v err=%v", inserted, err)
		}
		// 同 (user, request_key) 幂等插入返回原行，不覆盖。
		dup := *op
		dup.ID = "op-other"
		dup.RequestHash = "hash-different"
		dup.ResultsJSON = `[{"tampered":true}]`
		existing, inserted, err := InsertMCPWriteOperationIfAbsentTx(ctx, tx, &dup)
		if err != nil || inserted {
			t.Fatalf("duplicate insert: inserted=%v err=%v", inserted, err)
		}
		if existing == nil || existing.ID != "op-1" || existing.RequestHash != "hash-1" || existing.ResultsJSON != `[]` {
			t.Fatalf("existing operation = %+v", existing)
		}
		// 原始 INSERT 的唯一约束仍然报错（供 save_operation 捕获）。
		if err := InsertMCPWriteOperationTx(ctx, tx, op); err == nil {
			t.Fatal("raw duplicate insert should violate UNIQUE(user_id, request_key)")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetMCPWriteOperation(ctx, "op-1")
	if err != nil || got == nil {
		t.Fatalf("GetMCPWriteOperation: %+v, %v", got, err)
	}
	if got.UserID != "u1" || got.LedgerID != "l1" || got.Status != "pending" ||
		got.ErrorJSON != nil || got.LeaseID != nil || got.LeaseUntil != nil ||
		!got.CreatedAt.Equal(now) || !got.UpdatedAt.Equal(now) {
		t.Fatalf("operation roundtrip = %+v", got)
	}
	missing, err := s.GetMCPWriteOperation(ctx, "missing")
	if err != nil || missing != nil {
		t.Fatalf("missing operation = %+v, %v", missing, err)
	}
	byKey, err := s.GetMCPWriteOperationByKey(ctx, "u1", "key-1")
	if err != nil || byKey == nil || byKey.ID != "op-1" {
		t.Fatalf("GetMCPWriteOperationByKey = %+v, %v", byKey, err)
	}
	// 同 key 不同用户互不冲突。
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		return InsertMCPWriteOperationTx(ctx, tx, &MCPWriteOperation{
			ID: "op-u2", UserID: "u2", LedgerID: "l2", RequestKey: "key-1", RequestHash: "h",
			Kind: "create_transaction", Status: "pending", PlanJSON: `[]`, ResultsJSON: `[]`,
			CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute),
		})
	}); err != nil {
		t.Fatalf("same key for another user: %v", err)
	}
	list, err := s.ListMCPWriteOperations(ctx, "u1", "l1", 10)
	if err != nil || len(list) != 1 || list[0].ID != "op-1" {
		t.Fatalf("ListMCPWriteOperations = %+v, %v", list, err)
	}

	// CAS：status + 预期 lease（nil 表示要求 NULL）。
	updated := *got
	updated.Status = "running"
	updated.ResultsJSON = `[{"step":1,"status":"ok"}]`
	updated.UpdatedAt = now.Add(time.Second)
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return UpdateMCPWriteOperationCASTx(ctx, tx, &updated, "pending", nil)
	}); err != nil || !ok {
		t.Fatalf("CAS pending->running: ok=%v err=%v", ok, err)
	}
	stale := *got
	stale.Status = "completed"
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return UpdateMCPWriteOperationCASTx(ctx, tx, &stale, "pending", nil)
	}); err != nil || ok {
		t.Fatalf("stale CAS should fail: ok=%v err=%v", ok, err)
	}
	after, _ := s.GetMCPWriteOperation(ctx, "op-1")
	if after.Status != "running" || after.ResultsJSON != `[{"step":1,"status":"ok"}]` {
		t.Fatalf("after CAS = %+v", after)
	}

	// 租约：首次抢占成功；同 lease 可续；其他 lease 在未过期时失败；过期后可接管。
	t0 := now.Add(2 * time.Second)
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return AcquireMCPWriteOperationLeaseTx(ctx, tx, "op-1", "lease-a", t0.Add(5*time.Minute), t0)
	}); err != nil || !ok {
		t.Fatalf("acquire lease: ok=%v err=%v", ok, err)
	}
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return AcquireMCPWriteOperationLeaseTx(ctx, tx, "op-1", "lease-b", t0.Add(10*time.Minute), t0.Add(time.Second))
	}); err != nil || ok {
		t.Fatalf("other lease before expiry should fail: ok=%v err=%v", ok, err)
	}
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return AcquireMCPWriteOperationLeaseTx(ctx, tx, "op-1", "lease-a", t0.Add(6*time.Minute), t0.Add(time.Second))
	}); err != nil || !ok {
		t.Fatalf("renew same lease: ok=%v err=%v", ok, err)
	}
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return AcquireMCPWriteOperationLeaseTx(ctx, tx, "op-1", "lease-b", t0.Add(10*time.Minute), t0.Add(7*time.Minute))
	}); err != nil || !ok {
		t.Fatalf("takeover expired lease: ok=%v err=%v", ok, err)
	}
	leased, _ := s.GetMCPWriteOperation(ctx, "op-1")
	if leased.LeaseID == nil || *leased.LeaseID != "lease-b" || leased.LeaseUntil == nil {
		t.Fatalf("lease roundtrip = %+v", leased)
	}
	// 用错误 lease 做 CAS 失败；用当前 lease 做 CAS 成功。
	wrongLease := "lease-a"
	bad := *leased
	bad.Status = "completed"
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return UpdateMCPWriteOperationCASTx(ctx, tx, &bad, "running", &wrongLease)
	}); err != nil || ok {
		t.Fatalf("CAS with wrong lease should fail: ok=%v err=%v", ok, err)
	}
	ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		takeover := "lease-b"
		done := *leased
		done.Status = "completed"
		done.UpdatedAt = t0.Add(8 * time.Minute)
		return UpdateMCPWriteOperationCASTx(ctx, tx, &done, "running", &takeover)
	})
	if err != nil || !ok {
		t.Fatalf("CAS complete: ok=%v err=%v", ok, err)
	}
	// completed 后不能再抢租约。
	if ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return AcquireMCPWriteOperationLeaseTx(ctx, tx, "op-1", "lease-c", t0.Add(time.Hour), t0.Add(time.Hour))
	}); err != nil || ok {
		t.Fatalf("completed operation acquired lease: ok=%v err=%v", ok, err)
	}
	// 释放租约只影响匹配的 lease。
	done, _ := s.GetMCPWriteOperation(ctx, "op-1")
	if done.Status != "completed" {
		t.Fatalf("status = %q want completed", done.Status)
	}
	released, err := s.WithTxBool(ctx, func(tx *sql.Tx) (bool, error) {
		return ReleaseMCPWriteOperationLeaseTx(ctx, tx, "op-1", "lease-b", t0.Add(9*time.Minute))
	})
	if err != nil || !released {
		t.Fatalf("release lease: released=%v err=%v", released, err)
	}
	done, _ = s.GetMCPWriteOperation(ctx, "op-1")
	if done.LeaseID != nil || done.LeaseUntil != nil {
		t.Fatalf("lease not cleared: %+v", done)
	}
}

func (s *Store) WithTxCAS(ctx context.Context, fn func(tx *sql.Tx) (bool, error)) (bool, error) {
	var ok bool
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		ok, err = fn(tx)
		return err
	})
	return ok, err
}

func (s *Store) WithTxBool(ctx context.Context, fn func(tx *sql.Tx) (bool, error)) (bool, error) {
	return s.WithTxCAS(ctx, fn)
}

// TestMCPWriteOperationLeaseFailedRetryable 对齐上游 operations.py:87-110：
// 只排除 completed；failed 无租约或租约过期可重新抢占，未过期的他人租约仍受保护。
func TestMCPWriteOperationLeaseFailedRetryable(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedMCPFixture(t, s)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	insert := func(id, status string, leaseID *string, leaseUntil *time.Time) {
		t.Helper()
		op := &MCPWriteOperation{
			ID: id, UserID: "u1", LedgerID: "l1", RequestKey: "key-" + id, RequestHash: "h-" + id,
			Kind: "create_transaction", Status: status, PlanJSON: `[]`, ResultsJSON: `[]`,
			LeaseID: leaseID, LeaseUntil: leaseUntil, CreatedAt: now, UpdatedAt: now,
		}
		if err := s.WithTx(ctx, func(tx *sql.Tx) error {
			return InsertMCPWriteOperationTx(ctx, tx, op)
		}); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	acquire := func(id, lease string, leaseUntil, at time.Time) bool {
		t.Helper()
		ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
			return AcquireMCPWriteOperationLeaseTx(ctx, tx, id, lease, leaseUntil, at)
		})
		if err != nil {
			t.Fatalf("acquire %s: %v", id, err)
		}
		return ok
	}

	// failed 且无租约 → 可抢占续跑。
	insert("op-failed", "failed", nil, nil)
	if !acquire("op-failed", "lease-1", now.Add(5*time.Minute), now) {
		t.Fatal("failed operation without lease should be acquirable")
	}
	// 租约未过期的 failed 行不可被他人抢，但同一 lease 可续租。
	insert("op-failed-leased", "failed", new("lease-a"), new(now.Add(5*time.Minute)))
	if acquire("op-failed-leased", "lease-b", now.Add(10*time.Minute), now.Add(time.Minute)) {
		t.Fatal("failed operation with unexpired other lease should not be acquirable")
	}
	if !acquire("op-failed-leased", "lease-a", now.Add(6*time.Minute), now.Add(time.Minute)) {
		t.Fatal("failed operation should renew with same lease")
	}
	if !acquire("op-failed-leased", "lease-b", now.Add(10*time.Minute), now.Add(7*time.Minute)) {
		t.Fatal("failed operation with expired lease should be acquirable")
	}
	// partial 同样可续跑。
	insert("op-partial", "partial", nil, nil)
	if !acquire("op-partial", "lease-p", now.Add(5*time.Minute), now) {
		t.Fatal("partial operation without lease should be acquirable")
	}
	// completed 不可再抢。
	insert("op-completed", "completed", nil, nil)
	if acquire("op-completed", "lease-c", now.Add(5*time.Minute), now) {
		t.Fatal("completed operation should not be acquirable")
	}
}

//go:fix inline
func mcpStrPtr(v string) *string { return new(v) }

//go:fix inline
func mcpTimePtr(v time.Time) *time.Time { return new(v) }

func TestMCPStateRecordCRUDAndCAS(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedMCPFixture(t, s)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	mk := func(id, kind, status, data string, created time.Time, due *time.Time) *MCPStateRecord {
		return &MCPStateRecord{
			ID: id, UserID: "u1", LedgerID: "l1", Kind: kind, Status: status,
			DataJSON: data, NextDueAt: due, CreatedAt: created, UpdatedAt: created,
		}
	}
	due1 := now.Add(2 * time.Hour)
	due2 := now.Add(1 * time.Hour)
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, rec := range []*MCPStateRecord{
			mk("rec1", "import_plan", "ready", `{"items":[]}`, now, nil),
			mk("rec2", "recurring_rule", "active", `{"name":"rent"}`, now.Add(time.Second), &due1),
			mk("rec3", "recurring_rule", "active", `{"name":"salary"}`, now.Add(2*time.Second), &due2),
			mk("rec4", "recurring_rule", "paused", `{"name":"paused"}`, now.Add(3*time.Second), &due2),
			mk("rec5", "export", "ready", `{"csv":"a,b"}`, now.Add(4*time.Second), nil),
		} {
			if err := InsertMCPStateRecordTx(ctx, tx, rec); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetMCPStateRecord(ctx, "rec2")
	if err != nil || got == nil {
		t.Fatalf("GetMCPStateRecord: %+v %v", got, err)
	}
	if got.Revision != 1 || got.Status != "active" || got.Kind != "recurring_rule" ||
		got.NextDueAt == nil || !got.NextDueAt.Equal(due1) || got.CreatedAt.Format(time.RFC3339) != now.Add(time.Second).Format(time.RFC3339) {
		t.Fatalf("state record roundtrip = %+v", got)
	}
	missing, err := s.GetMCPStateRecord(ctx, "nope")
	if err != nil || missing != nil {
		t.Fatalf("missing state = %+v %v", missing, err)
	}

	// 分页 + 过滤 + total + 排序（created_at DESC, id DESC）。
	var paused = "paused"
	items, total, err := s.ListMCPStateRecords(ctx, MCPStateRecordFilter{
		UserID: "u1", LedgerID: "l1", Kind: "recurring_rule", Status: &paused, Limit: 10,
	})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != "rec4" {
		t.Fatalf("filtered list = total %d items %+v err %v", total, items, err)
	}
	items, total, err = s.ListMCPStateRecords(ctx, MCPStateRecordFilter{
		UserID: "u1", LedgerID: "l1", Kind: "recurring_rule", Limit: 2, Offset: 1,
	})
	if err != nil || total != 3 || len(items) != 2 || items[0].ID != "rec3" || items[1].ID != "rec2" {
		t.Fatalf("paged list = total %d items %+v err %v", total, items, err)
	}
	// 到期查询：只含 active 且 next_due_at <= t，按 next_due_at ASC。
	dueItems, err := s.ListDueMCPStateRecords(ctx, "recurring_rule", []string{"active", "executing"}, now.Add(90*time.Minute), 10)
	if err != nil || len(dueItems) != 1 || dueItems[0].ID != "rec3" {
		t.Fatalf("due list = %+v err %v", dueItems, err)
	}
	dueItems, err = s.ListDueMCPStateRecords(ctx, "recurring_rule", []string{"active", "executing"}, now.Add(3*time.Hour), 10)
	if err != nil || len(dueItems) != 2 || dueItems[0].ID != "rec3" || dueItems[1].ID != "rec2" {
		t.Fatalf("due list ordered = %+v err %v", dueItems, err)
	}
	if dueItems, err := s.ListDueMCPStateRecords(ctx, "recurring_rule", nil, now.Add(3*time.Hour), 10); err != nil || len(dueItems) != 0 {
		t.Fatalf("empty status set should return nothing: %+v %v", dueItems, err)
	}

	// CAS：revision 匹配才成功并递增；陈旧 revision 失败；跨用户不能改。
	upd := *got
	upd.Status = "executing"
	upd.DataJSON = `{"name":"rent","next_index":1}`
	upd.NextDueAt = nil
	upd.UpdatedAt = now.Add(5 * time.Minute)
	ok, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return UpdateMCPStateRecordCAS(ctx, tx, &upd, 1)
	})
	if err != nil || !ok || upd.Revision != 2 {
		t.Fatalf("CAS revision 1: ok=%v err=%v rec=%+v", ok, err, upd)
	}
	stale := *got
	stale.Status = "completed"
	ok, err = s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return UpdateMCPStateRecordCAS(ctx, tx, &stale, 1)
	})
	if err != nil || ok {
		t.Fatalf("stale CAS should fail: ok=%v err=%v", ok, err)
	}
	other := upd
	other.UserID = "u2"
	other.Status = "paused"
	ok, err = s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return UpdateMCPStateRecordCAS(ctx, tx, &other, 2)
	})
	if err != nil || ok {
		t.Fatalf("CAS with wrong user should fail: ok=%v err=%v", ok, err)
	}
	after, _ := s.GetMCPStateRecord(ctx, "rec2")
	if after.Revision != 2 || after.Status != "executing" || after.DataJSON != `{"name":"rent","next_index":1}` || after.NextDueAt != nil {
		t.Fatalf("after CAS = %+v", after)
	}
	// 删除。
	deleted, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return DeleteMCPStateRecordTx(ctx, tx, "u1", "rec5")
	})
	if err != nil || !deleted {
		t.Fatalf("delete state: %v %v", deleted, err)
	}
	if rec, _ := s.GetMCPStateRecord(ctx, "rec5"); rec != nil {
		t.Fatalf("r5 still exists: %+v", rec)
	}
}

func TestMCPSourceReferenceCRUDAndUnique(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedMCPFixture(t, s)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	refs := []*MCPSourceReference{
		{ID: "sr1", LedgerID: "l1", TxSyncID: "tx1", SourceSystem: "file", SourceID: "u1/row1",
			MetadataJSON: `{"row":1}`, CreatedByUserID: "u1", CreatedAt: now},
		{ID: "sr2", LedgerID: "l1", TxSyncID: "tx1", SourceSystem: "file", SourceID: "u1/row2",
			MetadataJSON: `{"row":2}`, CreatedByUserID: "u1", CreatedAt: now.Add(time.Second)},
		{ID: "sr3", LedgerID: "l1", TxSyncID: "tx2", SourceSystem: "bank", SourceID: "u1/row1",
			MetadataJSON: `{"row":3}`, CreatedByUserID: "u1", CreatedAt: now.Add(2 * time.Second)},
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, ref := range refs {
			if err := InsertMCPSourceReferenceTx(ctx, tx, ref); err != nil {
				return err
			}
		}
		// 同 (ledger, system, source_id) 唯一冲突。
		dup := *refs[0]
		dup.ID = "sr-dup"
		if err := InsertMCPSourceReferenceTx(ctx, tx, &dup); err == nil {
			t.Fatal("duplicate source identity should fail")
		}
		// 同 source 标识在不同账本允许。
		otherLedger := *refs[0]
		otherLedger.ID = "sr-l2"
		otherLedger.LedgerID = "l2"
		otherLedger.CreatedByUserID = "u2"
		return InsertMCPSourceReferenceTx(ctx, tx, &otherLedger)
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetMCPSourceReference(ctx, "sr2")
	if err != nil || got == nil || got.TxSyncID != "tx1" || got.MetadataJSON != `{"row":2}` || !got.CreatedAt.Equal(now.Add(time.Second)) {
		t.Fatalf("GetMCPSourceReference = %+v %v", got, err)
	}
	bySource, err := s.FindMCPSourceReferenceBySource(ctx, "l1", "file", "u1/row2")
	if err != nil || bySource == nil || bySource.ID != "sr2" {
		t.Fatalf("FindMCPSourceReferenceBySource = %+v %v", bySource, err)
	}
	byTx, err := s.ListMCPSourceReferencesByTx(ctx, "l1", "tx1")
	if err != nil || len(byTx) != 2 || byTx[0].ID != "sr1" || byTx[1].ID != "sr2" {
		t.Fatalf("ListMCPSourceReferencesByTx = %+v %v", byTx, err)
	}
	deleted, err := s.WithTxCAS(ctx, func(tx *sql.Tx) (bool, error) {
		return DeleteMCPSourceReferenceTx(ctx, tx, "l1", "sr1")
	})
	if err != nil || !deleted {
		t.Fatalf("delete source: %v %v", deleted, err)
	}
	// 删除后同一来源标识可重新挂接。
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		again := *refs[0]
		again.ID = "sr1-new"
		return InsertMCPSourceReferenceTx(ctx, tx, &again)
	}); err != nil {
		t.Fatalf("reinsert after delete: %v", err)
	}
	// 删除账本级联清空。
	if _, err := s.db.ExecContext(ctx, `DELETE FROM ledgers WHERE id = 'l1'`); err != nil {
		t.Fatal(err)
	}
	if left, err := s.ListMCPSourceReferencesByTx(ctx, "l1", "tx1"); err != nil || len(left) != 0 {
		t.Fatalf("ledger cascade left refs: %+v %v", left, err)
	}
}

func TestMCPCallLogInsertAndPrune(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedMCPFixture(t, s)
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	insert := func(tool, called string) {
		t.Helper()
		if err := s.InsertMCPCallLog(ctx, MCPCallLogRecord{
			UserID: "u1", ToolName: tool, Status: "ok", DurationMS: 7, CalledAt: mustParseStoreTime(t, called),
		}); err != nil {
			t.Fatalf("InsertMCPCallLog: %v", err)
		}
	}
	insert("a", FormatTime(base.Add(-31*24*time.Hour)))
	insert("b", FormatTime(base.Add(-30*24*time.Hour)))
	insert("c", FormatTime(base.Add(-30*24*time.Hour+time.Microsecond)))
	insert("d", FormatTime(base))

	// 严格早于 cutoff 删除：-31d 删除；恰在 -30d 与之后保留。
	n, err := s.PruneMCPCallLogs(ctx, base.Add(-30*24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("PruneMCPCallLogs = %d, %v want 1", n, err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT tool_name FROM mcp_call_logs ORDER BY called_at`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tools []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tools = append(tools, name)
	}
	if len(tools) != 3 || tools[0] != "b" || tools[1] != "c" || tools[2] != "d" {
		t.Fatalf("remaining tool logs = %v want [b c d]", tools)
	}
	// PAT 元数据可空；带元数据写入也正常。
	patID, patPrefix, patName, errMsg, summary, ip := "p1", "bcmcp_ab", "Claude", "boom", "limit=5", "1.2.3.4"
	if err := s.InsertMCPCallLog(ctx, MCPCallLogRecord{
		UserID: "u1", PATID: &patID, PATPrefix: &patPrefix, PATName: &patName,
		ToolName: "search", Status: "error", ErrorMessage: &errMsg, ArgsSummary: &summary,
		DurationMS: 12, ClientIP: &ip, CalledAt: base,
	}); err != nil {
		t.Fatalf("InsertMCPCallLog full: %v", err)
	}
	var gotPrefix, gotName, gotErr, gotSummary, gotIP sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT pat_prefix, pat_name, error_message, args_summary, client_ip
		FROM mcp_call_logs WHERE tool_name='search'`).Scan(&gotPrefix, &gotName, &gotErr, &gotSummary, &gotIP); err != nil {
		t.Fatal(err)
	}
	if gotPrefix.String != patPrefix || gotName.String != patName || gotErr.String != errMsg ||
		gotSummary.String != summary || gotIP.String != ip {
		t.Fatalf("call log metadata = %q %q %q %q %q", gotPrefix.String, gotName.String, gotErr.String, gotSummary.String, gotIP.String)
	}
	// 不存在的连接错误不会被忽略：关闭 store 后再写应报错（验证错误语义存在）。
	_ = s.Close()
	if err := s.InsertMCPCallLog(ctx, MCPCallLogRecord{UserID: "u1", ToolName: "x", Status: "ok", CalledAt: base}); err == nil {
		t.Fatal("InsertMCPCallLog on closed store should return error")
	}
}

func mustParseStoreTime(t *testing.T, raw string) time.Time {
	t.Helper()
	parsed, err := time.Parse("2006-01-02 15:04:05.000000", raw)
	if err != nil {
		t.Fatalf("parse time %q: %v", raw, err)
	}
	return parsed
}
