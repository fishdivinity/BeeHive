package store

// backupRunTargetsRemoteFKMigration 去掉 backup_run_targets.remote_id 对 backup_remotes 的外键。
//
// 历史 run 的 target 保留旧 remote_id（响应仍输出旧 id + remote_name:null），
// remote 删除只受 backup_schedule_remotes 的引用约束；否则跑过一次备份的 remote 永远删不掉。
// 已发布的 v7 不修改，通过重建表完成。
var backupRunTargetsRemoteFKMigration = migration{
	Version: 8,
	Name:    "backup_run_targets_drop_remote_fk",
	Stmts: []string{
		`CREATE TABLE backup_run_targets_v8 (
			id               INTEGER PRIMARY KEY AUTOINCREMENT,
			run_id           INTEGER NOT NULL REFERENCES backup_runs(id) ON DELETE CASCADE,
			remote_id        INTEGER NOT NULL,
			status           TEXT NOT NULL DEFAULT 'pending',
			started_at       TEXT,
			finished_at      TEXT,
			bytes_transferred INTEGER,
			error_message    TEXT
		)`,
		`INSERT INTO backup_run_targets_v8
			(id, run_id, remote_id, status, started_at, finished_at, bytes_transferred, error_message)
			SELECT id, run_id, remote_id, status, started_at, finished_at, bytes_transferred, error_message
			FROM backup_run_targets`,
		`DROP TABLE backup_run_targets`,
		`ALTER TABLE backup_run_targets_v8 RENAME TO backup_run_targets`,
		`CREATE INDEX idx_backup_run_targets_run ON backup_run_targets(run_id)`,
		`CREATE INDEX idx_backup_run_targets_remote ON backup_run_targets(remote_id)`,
	},
}
