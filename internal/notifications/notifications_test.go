package notifications

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

type testEnv struct {
	t   *testing.T
	st  *store.Store
	svc *Service
	now time.Time
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "notifications.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	env := &testEnv{
		t:   t,
		st:  st,
		now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	env.svc = New(st, Options{
		Now:                    func() time.Time { return env.now },
		BackupSchedulerEnabled: true,
		SchedulerTimezone:      "UTC",
	})
	return env
}

func (e *testEnv) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.st.DB().ExecContext(e.t.Context(), query, args...); err != nil {
		e.t.Fatalf("exec %q: %v", query, err)
	}
}

func (e *testEnv) seedUser(id string, admin bool) {
	e.t.Helper()
	adminInt := 0
	if admin {
		adminInt = 1
	}
	e.exec(`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
		VALUES (?, ?, 'x', ?, 1, ?)`, id, id+"@example.com", adminInt, store.FormatTime(e.now))
}

func (e *testEnv) seedCategory(userID, syncID, name, kind, level, parentSyncID, parentName string) {
	e.t.Helper()
	var parentID, parentNameVal any
	if parentSyncID != "" {
		parentID = parentSyncID
	}
	if parentName != "" {
		parentNameVal = parentName
	}
	e.exec(`INSERT INTO user_category_projection
		(user_id, sync_id, name, kind, level, parent_sync_id, parent_name, source_change_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0)`, userID, syncID, name, kind, level, parentID, parentNameVal)
}

func (e *testEnv) seedDevice(userID, deviceID, name string, revoked bool) {
	e.t.Helper()
	var revokedAt any
	if revoked {
		revokedAt = store.FormatTime(e.now)
	}
	e.exec(`INSERT INTO devices(id,user_id,name,platform,last_seen_at,created_at,revoked_at)
		VALUES (?, ?, ?, 'ios', ?, ?, ?)`, deviceID, userID, name, store.FormatTime(e.now),
		store.FormatTime(e.now), revokedAt)
}

func (e *testEnv) seedFailure(deviceID, direction, incidentID string, count int, reason string, first, last time.Time) {
	e.t.Helper()
	e.exec(`INSERT INTO device_sync_failures
		(device_id,direction,incident_id,failure_count,reason,first_failed_at,last_failed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, deviceID, direction, incidentID, count, reason,
		store.FormatTime(first), store.FormatTime(last))
}

func (e *testEnv) seedSchedule(userID, name, cron string, effective time.Time, enabled bool) int64 {
	e.t.Helper()
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}
	res, err := e.st.DB().ExecContext(e.t.Context(), `INSERT INTO backup_schedules
		(user_id,name,enabled,cron_expr,cron_effective_at,created_at,updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, userID, name, enabledInt, cron, store.FormatTime(effective),
		store.FormatTime(effective), store.FormatTime(effective))
	if err != nil {
		e.t.Fatalf("seed schedule: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (e *testEnv) seedRun(userID string, scheduleID int64, status string, started, finished time.Time) int64 {
	e.t.Helper()
	res, err := e.st.DB().ExecContext(e.t.Context(), `INSERT INTO backup_runs
		(user_id,schedule_id,started_at,finished_at,status,log_text)
		VALUES (?, ?, ?, ?, ?, 'private log')`, userID, scheduleID,
		store.FormatTime(started), store.FormatTime(finished), status)
	if err != nil {
		e.t.Fatalf("seed run: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (e *testEnv) list(userID string, admin bool) []any {
	e.t.Helper()
	items, err := e.svc.List(context.Background(), userID, admin)
	if err != nil {
		e.t.Fatalf("list: %v", err)
	}
	return items
}

func TestNoticeIDMatchesPythonCompactJSON(t *testing.T) {
	cases := []struct {
		want string
		args []any
	}{
		{
			"category_missing_parent:0c03f7bceb4845fd458a425e54bfb61e96c45d41c16e5b0eb61ce0a182a36da5",
			[]any{"category_missing_parent", "u1", []any{[]any{"child", "用户的子分类", nil, "旧分类", nil}}},
		},
		{
			"backup_schedule_issue:1f5fc8d11d7efef56bacb674c1c7ebcfb18e6796e2d625b202f225328243fb9f",
			[]any{"backup_schedule_issue", "u1", int64(1), "2026-01-02T03:04:05+00:00"},
		},
		{
			"device_sync_failure:9de1544d9c2574d9d48db43246ce487dee5b3d6369f57bc5786f532bbfd11817",
			[]any{"device_sync_failure", "u1", "dev-1", []string{"inc-1", "inc-2"}},
		},
		{
			"device_sync_failure:a07949446d360a9b902a1c8ed417d17bb14ec4b603799a297bb117269c037557",
			[]any{"device_sync_failure", "inc-1"},
		},
		{
			"category_missing_parent:8982add6469d9623af68faa42c18bbae63ce56865be1cd9ec853a30bed06c052",
			[]any{"category_missing_parent", "u1", []any{[]any{"child", "含\"引号\\反斜杠\n换行", "parent", "父名", int64(7)}}},
		},
		{
			"backup_schedule_issue:cca9990896a4df2f9f2be97e2ad2368168acc14f44eecd5b1a5a52dedff8e984",
			[]any{"backup_schedule_issue", "u1", int64(1), "2026-01-02T03:04:05.120000+00:00"},
		},
	}
	for _, tc := range cases {
		got, err := noticeID(tc.args[0].(string), tc.args[1:]...)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("noticeID(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestCategoryNoticeIDUsesParentEventSequence(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("u1", false)
	env.exec(`INSERT INTO change_log
		(seq,scope,scope_key,ledger_id,user_id,entity_type,entity_sync_id,action,payload,updated_at,updated_by_device_id,created_at)
		VALUES (7,'user','u1',NULL,'u1','category','parent','delete','{}',?, '', ?)`,
		store.FormatTime(env.now), store.FormatTime(env.now))
	env.seedCategory("u1", "child", "用户的子分类", "expense", "2", "parent", "旧分类")
	items := env.list("u1", false)
	if len(items) != 1 {
		t.Fatalf("items = %#v", items)
	}
	notice := items[0].(*CategoryNotice)
	// Python oracle: notice_id("category_missing_parent","u1",[("child","用户的子分类","parent","旧分类",7)])
	if want := "category_missing_parent:a3292f30aeca4f042a1cfecdba994d02f7ee896820e5f9975603da6f99e4c297"; notice.ID != want {
		t.Fatalf("id = %s want %s", notice.ID, want)
	}
}

func TestCategoryNoticeLifecycleAndPersonalReceipts(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("u1", false)
	env.seedUser("u2", false)
	if got := env.list("u1", false); got == nil || len(got) != 0 {
		t.Fatalf("empty list = %#v, want non-nil empty", got)
	}
	env.seedCategory("u1", "child", "用户的子分类", "expense", "2", "", "旧分类")

	items := env.list("u1", false)
	if len(items) != 1 {
		t.Fatalf("owner notices = %#v", items)
	}
	notice, ok := items[0].(*CategoryNotice)
	if !ok {
		t.Fatalf("notice type = %T", items[0])
	}
	if notice.ID != "category_missing_parent:0c03f7bceb4845fd458a425e54bfb61e96c45d41c16e5b0eb61ce0a182a36da5" ||
		notice.Type != "category_missing_parent" || !notice.Unread || notice.Count != 1 ||
		len(notice.Categories) != 1 || notice.Categories[0].ID != "child" ||
		notice.Categories[0].Name == nil || *notice.Categories[0].Name != "用户的子分类" ||
		notice.Categories[0].ParentName == nil || *notice.Categories[0].ParentName != "旧分类" {
		t.Fatalf("category notice = %+v", notice)
	}
	if other := env.list("u2", false); len(other) != 0 {
		t.Fatalf("other user notices = %#v", other)
	}

	// 对他人或错误的回执键无效；重复标为已读保持幂等。
	if err := env.svc.MarkRead(t.Context(), "u2", false, []string{notice.ID}); err != nil {
		t.Fatal(err)
	}
	if again, _ := env.list("u1", false)[0].(*CategoryNotice); !again.Unread {
		t.Fatal("other user's receipt must not mark owner read")
	}
	for range 2 {
		if err := env.svc.MarkRead(t.Context(), "u1", false, []string{notice.ID}); err != nil {
			t.Fatal(err)
		}
	}
	read, _ := env.list("u1", false)[0].(*CategoryNotice)
	if read.Unread {
		t.Fatal("owner notice should be read")
	}

	// 修复父分类后通知消失。
	env.seedCategory("u1", "parent", "旧分类", "expense", "1", "", "")
	if items := env.list("u1", false); len(items) != 0 {
		t.Fatalf("resolved notices = %#v", items)
	}
	// 新问题有新的 id，旧的已读不会盖到它。
	env.seedCategory("u1", "new-child", "新子分类", "expense", "2", "", "新的旧分类")
	fresh := env.list("u1", false)
	if len(fresh) != 1 {
		t.Fatalf("new notices = %#v", fresh)
	}
	newNotice := fresh[0].(*CategoryNotice)
	if newNotice.ID == notice.ID || !newNotice.Unread || *newNotice.Categories[0].Name != "新子分类" {
		t.Fatalf("new category notice = %+v", newNotice)
	}
}

func TestCategoryNoticePreviewKeepsFullCount(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("u1", false)
	for _, id := range []string{"c6", "c1", "c4", "c2", "c5", "c3"} {
		env.seedCategory("u1", id, "子-"+id, "expense", "2", "", "缺父")
	}
	items := env.list("u1", false)
	if len(items) != 1 {
		t.Fatalf("items = %#v", items)
	}
	notice := items[0].(*CategoryNotice)
	if notice.Count != 6 || len(notice.Categories) != 5 {
		t.Fatalf("count=%d preview=%d", notice.Count, len(notice.Categories))
	}
	for i, want := range []string{"c1", "c2", "c3", "c4", "c5"} {
		if notice.Categories[i].ID != want {
			t.Fatalf("category[%d]=%s want %s", i, notice.Categories[i].ID, want)
		}
	}
}

func TestBackupNoticeLifecycleAndOverdue(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("u1", true)
	env.seedUser("u2", true)
	env.seedUser("member", false)
	sid := env.seedSchedule("u1", "家庭夜间备份", "0 4 * * *", env.now, true)
	first := env.seedRun("u1", sid, "failed", env.now.Add(time.Second), env.now.Add(time.Second))
	_ = first
	if items := env.list("u1", true); len(items) != 0 {
		t.Fatalf("single failed run should not notify: %#v", items)
	}
	failed := env.seedRun("u1", sid, "failed", env.now.Add(2*time.Second), env.now.Add(2*time.Second))
	items := env.list("u1", true)
	if len(items) != 1 {
		t.Fatalf("admin notices = %#v", items)
	}
	notice := items[0].(*BackupNotice)
	if notice.ID != "backup_schedule_issue:1f5fc8d11d7efef56bacb674c1c7ebcfb18e6796e2d625b202f225328243fb9f" ||
		notice.Reason != "failed" || notice.Count != 2 || notice.RunID == nil || *notice.RunID != failed ||
		notice.ScheduleID != sid || notice.ScheduleName != "家庭夜间备份" || !notice.Unread {
		t.Fatalf("backup notice = %+v", notice)
	}
	if raw, _ := json.Marshal(notice); strings.Contains(string(raw), "private log") {
		t.Fatalf("notice leaked run log: %s", raw)
	}
	if err := env.svc.MarkRead(t.Context(), "u1", true, []string{notice.ID}); err != nil {
		t.Fatal(err)
	}
	// partial 仍属同一失败期，id 不变且保持已读。
	env.seedRun("u1", sid, "running", env.now.Add(3*time.Second), env.now.Add(3*time.Second))
	partial := env.seedRun("u1", sid, "partial", env.now.Add(4*time.Second), env.now.Add(4*time.Second))
	again := env.list("u1", true)[0].(*BackupNotice)
	if again.ID != notice.ID || again.Unread || again.Reason != "partial" || *again.RunID != partial {
		t.Fatalf("partial notice = %+v", again)
	}
	if other := env.list("u2", true); len(other) != 0 {
		t.Fatalf("other admin should not see schedule: %#v", other)
	}
	memberSID := env.seedSchedule("member", "member plan", "0 4 * * *", env.now, true)
	env.seedRun("member", memberSID, "partial", env.now.Add(time.Second), env.now.Add(time.Second))
	if got := env.list("member", false); len(got) != 0 {
		t.Fatalf("non-admin should not get backup notice: %#v", got)
	}
	// 成功备份结束当前失败期并刷新 since。
	successAt := env.now.Add(10 * time.Second)
	env.seedRun("u1", sid, "succeeded", successAt, successAt)
	if got := env.list("u1", true); len(got) != 0 {
		t.Fatalf("after success notices = %#v", got)
	}
	newPartial := env.seedRun("u1", sid, "partial", successAt.Add(time.Second), successAt.Add(time.Second))
	fresh := env.list("u1", true)[0].(*BackupNotice)
	if fresh.ID == notice.ID || !fresh.Unread || *fresh.RunID != newPartial {
		t.Fatalf("new incident notice = %+v", fresh)
	}
	env.exec(`UPDATE backup_schedules SET enabled = 0 WHERE id = ?`, sid)
	if got := env.list("u1", true); len(got) != 0 {
		t.Fatalf("disabled schedule notices = %#v", got)
	}

	// 过期判断用 cron 与 cron_effective_at，不依赖缓存的 next_run_at。
	env.seedUser("overdue-admin", true)
	effective := env.now.Add(-2 * time.Hour)
	overdueSID := env.seedSchedule("overdue-admin", "overdue", "* * * * *", effective, true)
	env.exec(`UPDATE backup_schedules SET next_run_at = ? WHERE id = ?`,
		store.FormatTime(env.now.Add(time.Minute)), overdueSID)
	overdueItems := env.list("overdue-admin", true)
	if len(overdueItems) != 1 {
		t.Fatalf("overdue notices = %#v", overdueItems)
	}
	overdue := overdueItems[0].(*BackupNotice)
	if overdue.Reason != "overdue" || overdue.RunID != nil || overdue.Count != 0 ||
		overdue.At != "2026-01-02T01:05:00+00:00" {
		t.Fatalf("overdue notice = %+v", overdue)
	}
	env.svc.backupSchedulerEnabled = false
	if got := env.list("overdue-admin", true); len(got) != 0 {
		t.Fatalf("disabled scheduler notices = %#v", got)
	}
	env.svc.backupSchedulerEnabled = true
	// count=1 failed 且已过期：reason=overdue，但 run_id 仍指向那个唯一失败 run（at 取应触发时刻）。
	env.seedUser("single-failed", true)
	sfSID := env.seedSchedule("single-failed", "single failed", "* * * * *", effective, true)
	sfRun := env.seedRun("single-failed", sfSID, "failed", env.now.Add(-time.Hour), env.now.Add(-time.Hour))
	sfItems := env.list("single-failed", true)
	if len(sfItems) != 1 {
		t.Fatalf("single failed overdue notices = %#v", sfItems)
	}
	sf := sfItems[0].(*BackupNotice)
	if sf.Reason != "overdue" || sf.Count != 1 || sf.RunID == nil || *sf.RunID != sfRun ||
		sf.At != "2026-01-02T01:05:00+00:00" {
		t.Fatalf("single failed overdue notice = %+v", sf)
	}
	env.seedRun("overdue-admin", overdueSID, "succeeded", env.now.Add(-time.Minute), env.now.Add(-time.Minute))
	if got := env.list("overdue-admin", true); len(got) != 0 {
		t.Fatalf("overdue after success = %#v", got)
	}
	// 修改 cron 会写新的 effective_at（路由层负责）；这里模拟更新后消除过期。
	env.exec(`UPDATE backup_schedules SET cron_expr = '0 5 * * *', cron_effective_at = ? WHERE id = ?`,
		store.FormatTime(env.now), overdueSID)
	if got := env.list("overdue-admin", true); len(got) != 0 {
		t.Fatalf("after reschedule notices = %#v", got)
	}
}

func TestDeviceNoticeThresholdReceiptsAndRecovery(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("owner", false)
	env.seedUser("other", false)
	env.seedDevice("owner", "dev-1", "Pixel", false)
	env.seedDevice("owner", "dev-revoked", "旧手机", true)
	env.seedDevice("other", "dev-2", "Other", false)
	t1 := env.now.Add(-2 * time.Minute)
	t2 := env.now.Add(-time.Minute)
	// 方向排序 pull 在 push 之前；行顺序与 provider 的排序一致。
	env.seedFailure("dev-1", "push", "inc-1", 3, store.SyncFailureReasonChangesRejected, t1, t2)
	env.seedFailure("dev-1", "pull", "inc-2", 3, store.SyncFailureReasonServerError, t1, t2)
	env.seedFailure("dev-revoked", "push", "inc-revoked", 4, store.SyncFailureReasonChangesRejected, t1, t2)
	env.seedFailure("dev-2", "push", "inc-other", 3, store.SyncFailureReasonChangesRejected, t1, t2)

	items := env.list("owner", false)
	if len(items) != 1 {
		t.Fatalf("owner device notices = %#v", items)
	}
	notice, ok := items[0].(*DeviceSyncNotice)
	if !ok {
		t.Fatalf("notice type = %T", items[0])
	}
	if notice.DeviceID != "dev-1" || notice.DeviceName != "Pixel" || len(notice.Failures) != 2 ||
		notice.Failures[0].Direction != "pull" || notice.Failures[0].Reason != store.SyncFailureReasonServerError ||
		notice.Failures[0].Count != 3 || notice.Failures[1].Direction != "push" ||
		notice.Failures[1].FirstFailedAt != "2026-01-02T03:02:05+00:00" ||
		notice.Failures[1].LastFailedAt != "2026-01-02T03:03:05+00:00" {
		t.Fatalf("device notice = %+v", notice)
	}
	// 精确对齐 Python：维度顺序为 [pull(inc-2), push(inc-1)]。
	wantGroupID, _ := noticeID("device_sync_failure", "owner", "dev-1", []string{"inc-2", "inc-1"})
	if notice.ID != wantGroupID {
		t.Fatalf("device notice id = %s want %s", notice.ID, wantGroupID)
	}
	otherItems := env.list("other", false)
	if got := otherItems[0].(*DeviceSyncNotice); got.DeviceID != "dev-2" {
		t.Fatalf("other device notice = %+v", got)
	}

	if err := env.svc.MarkRead(t.Context(), "owner", false, []string{notice.ID}); err != nil {
		t.Fatal(err)
	}
	if got := env.list("owner", false)[0].(*DeviceSyncNotice); got.Unread {
		t.Fatal("notice should be read after marking")
	}
	// 一个方向恢复：整组 id 变化，但其余方向的 incident 回执仍保留为已读。
	if err := env.st.ClearDeviceSyncFailure(t.Context(), "dev-1", "pull"); err != nil {
		t.Fatal(err)
	}
	remaining := env.list("owner", false)[0].(*DeviceSyncNotice)
	if remaining.ID == notice.ID || len(remaining.Failures) != 1 || remaining.Failures[0].Direction != "push" || remaining.Unread {
		t.Fatalf("remaining device notice = %+v", remaining)
	}
	if err := env.st.ClearDeviceSyncFailure(t.Context(), "dev-1", "push"); err != nil {
		t.Fatal(err)
	}
	if got := env.list("owner", false); len(got) != 0 {
		t.Fatalf("after recovery notices = %#v", got)
	}
}

func TestStoreSyncFailureStreakAndRecovery(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("u1", false)
	env.seedDevice("u1", "dev-1", "Phone", false)
	t1 := env.now
	if err := env.st.RecordDeviceSyncFailure(t.Context(), "dev-1", store.SyncDirectionPush, store.SyncFailureReasonChangesRejected, t1); err != nil {
		t.Fatal(err)
	}
	rows, err := env.st.ListDeviceSyncFailures(t.Context(), "dev-1")
	if err != nil || len(rows) != 1 || rows[0].FailureCount != 1 || rows[0].IncidentID == "" {
		t.Fatalf("after first failure rows=%+v err=%v", rows, err)
	}
	incident := rows[0].IncidentID
	t2 := t1.Add(time.Minute)
	if err := env.st.RecordDeviceSyncFailure(t.Context(), "dev-1", store.SyncDirectionPush, store.SyncFailureReasonServerError, t2); err != nil {
		t.Fatal(err)
	}
	rows, _ = env.st.ListDeviceSyncFailures(t.Context(), "dev-1")
	if len(rows) != 1 || rows[0].FailureCount != 2 || rows[0].IncidentID != incident ||
		rows[0].Reason != store.SyncFailureReasonServerError || !rows[0].FirstFailed.Equal(t1) ||
		!rows[0].LastFailed.Equal(t2) {
		t.Fatalf("after second failure rows=%+v", rows)
	}
	if err := env.st.ClearDeviceSyncFailure(t.Context(), "dev-1", store.SyncDirectionPush); err != nil {
		t.Fatal(err)
	}
	rows, _ = env.st.ListDeviceSyncFailures(t.Context(), "dev-1")
	if len(rows) != 0 {
		t.Fatalf("after recovery rows=%+v", rows)
	}
}

func TestBulkReadOnlyAcknowledgesDisplayedIncidents(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("admin", true)
	for i := range 22 {
		sid := env.seedSchedule("admin", "plan", "0 4 * * *", env.now, true)
		env.seedRun("admin", sid, "partial", env.now.Add(time.Duration(i)*time.Second), env.now.Add(time.Duration(i+1)*time.Second))
	}
	known := env.list("admin", true)
	if len(known) != 22 {
		t.Fatalf("known notices = %d", len(known))
	}
	ids := make([]string, 0, len(known))
	for _, item := range known {
		ids = append(ids, item.(*BackupNotice).ID)
	}
	// 读取前出现的新分类异常不在请求 ids 中，不能被批量已读覆盖。
	env.seedCategory("admin", "orphan", "后来出现的异常", "expense", "2", "", "缺父")
	if err := env.svc.MarkRead(t.Context(), "admin", true, ids); err != nil {
		t.Fatal(err)
	}
	after := env.list("admin", true)
	unreadTypes := make([]string, 0)
	for _, item := range after {
		switch v := item.(type) {
		case *BackupNotice:
			if v.Unread {
				unreadTypes = append(unreadTypes, v.Type)
			}
		case *CategoryNotice:
			if v.Unread {
				unreadTypes = append(unreadTypes, v.Type)
			}
		}
	}
	if len(unreadTypes) != 1 || unreadTypes[0] != "category_missing_parent" {
		t.Fatalf("unread after bulk mark = %v", unreadTypes)
	}
}

func TestProviderOrderIsBackupDeviceCategory(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser("admin", true)
	env.seedDevice("admin", "dev-1", "Phone", false)
	env.seedFailure("dev-1", "push", "inc-1", 3, store.SyncFailureReasonChangesRejected, env.now, env.now)
	env.seedCategory("admin", "child", "子分类", "expense", "2", "", "缺父")
	sid := env.seedSchedule("admin", "plan", "0 4 * * *", env.now, true)
	env.seedRun("admin", sid, "partial", env.now.Add(time.Second), env.now.Add(time.Second))
	items := env.list("admin", true)
	if len(items) != 3 {
		t.Fatalf("items len = %d", len(items))
	}
	types := []string{}
	for _, item := range items {
		switch v := item.(type) {
		case *BackupNotice:
			types = append(types, v.Type)
		case *DeviceSyncNotice:
			types = append(types, v.Type)
		case *CategoryNotice:
			types = append(types, v.Type)
		}
	}
	want := []string{"backup_schedule_issue", "device_sync_failure", "category_missing_parent"}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("provider order = %v want %v", types, want)
		}
	}
}
