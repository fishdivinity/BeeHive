// Package sync 是移动端同步通道（push/pull/full）的应用核心。
//
// 它只消费 internal/contract 的生成物与 internal/store 的存储原语；HTTP 路由、
// WebSocket 广播与设备鉴权在调用方。数据不变量：变更事件、实体状态与读模型投影
// 在同一事务内写入，序号只在写锁内分配。
package sync
