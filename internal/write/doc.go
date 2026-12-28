// Package write 是 Web 写路径（/write/*）的纯核心引擎，不依赖 HTTP。
//
// 职责：幂等键协议、Web 写请求语义（absent vs null）、投影与事件发射、
// 批量上限与顺序契约。handler 负责版本门禁、scope、角色与 JSON 解码，
// 再把归一化后的 payload map 交给本包；map 的键存在性承载 absent/null 语义。
//
// 所有写入（业务行、投影、change_log、entity、幂等回执）都在同一个
// store.WithTx 事务里完成；失败整事务回滚。
package write
