// Package redact 对插件外发的文本做隐私脱敏，并提供写 stderr 的中文日志函数。
//
// 发往 Hub 的错误与诊断、插件日志以及转写的 Kiro CLI stderr 都先经本包处理：
// 用户主目录的绝对路径替换为 ~，访问令牌、OAuth 授权 URL、URL 中的凭据、图片与其他
// base64 数据、AWS ARN、AWS 账号 ID 与邮箱被剔除，转写的 stderr 单行截断到 2000 个字符以内。
// 日志函数只接受常量消息与结构化元数据，不记录消息正文。
package redact
