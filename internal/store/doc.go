// Package store 持有数据库连接池、事务入口、迁移与跨领域共享的存储原语。
//
// 本包提供同步通道的存储原语：change_log（唯一权威源，只追加）、entity（当前状态）、
// sync_cursors（设备游标），以及不依赖 AUTOINCREMENT 的序号取号。
// 业务域可以持有自己的手写 SQL（不用 ORM）；共享约束（附件引用、角色判定、路径、
// 事务内重扫）必须收敛到单一实现，routers/MCP 协议层不得直接持久化。
package store
