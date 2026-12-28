// Package config 解析环境变量与 .env 文件，并在启动期拒绝不安全的组合。
//
// 键清单由契约生成（见 contract.ConfigKeys），这里只负责取值、类型转换与校验。
package config
