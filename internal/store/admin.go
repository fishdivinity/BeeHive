package store

import "database/sql"

// DB 暴露底层句柄，供 admin 等外围域在同一连接池上执行自己的查询。
//
// 限制与 WithTx 相同：连接池上限为 1，事务打开期间不能再走 DB() 取连接。
func (s *Store) DB() *sql.DB { return s.db }
