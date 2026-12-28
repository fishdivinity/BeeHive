// Package store 是数据访问的唯一出口：所有 SQL 只在这里出现。
//
// 本包提供同步通道的存储原语：change_log（唯一权威源，只追加）、entity（当前状态）、
// sync_cursors（设备游标），以及不依赖 AUTOINCREMENT 的序号取号。
// 合并、投影、快照这类业务规则在各自的引擎包里。
package store
