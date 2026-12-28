// Package payload 定义实体载荷在存储字节与业务字段之间的编解码边界。
//
// 数据库、全量快照与变更事件里的载荷以字节流转；同步、写入与读取的业务逻辑
// 只消费解码后的字段视图。当前实现处理明文：解码保留 json.Number，编码沿用
// pyjson 的字节格式，不改变现有响应或落库字节。
//
// 同步所需的可见元数据（entity_type、entity_sync_id、action、updated_at、ledger_id、
// user_id、版本号等）仍由 change_log/entity 的列承载，不放进载荷视图；视图只含业务字段。
package payload
