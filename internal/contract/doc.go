// Package contract 承载线协议契约的机器可读形态。
//
// spec/contract.json 是契约的权威定义；contractgen gen 把它渲染成 Go 常量表，
// check 校验生成物是否与 spec 一致。spec 与生成物都提交进仓库。
package contract
