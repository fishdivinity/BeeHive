package store

import "database/sql"

// DB 暴露写连接池，供迁移、备份与确实需要写入的外围域使用。
//
// 限制与 WithTx 相同：写池上限为 1，写事务打开期间不能再走 DB() 取连接。
// 只读查询使用 ReadDB() 或 WithReadTx；不要用写连接池做长事务或慢 I/O。
func (s *Store) DB() *sql.DB { return s.db }

// ReadDB 暴露 WAL 只读连接池。查询只能是 SELECT/PRAGMA；连接带 query_only，
// 写入会被 SQLite 拒绝。内存库没有独立读池，返回与 DB 相同的句柄。
func (s *Store) ReadDB() *sql.DB {
	if s.rdb == nil {
		return s.db
	}
	return s.rdb
}
