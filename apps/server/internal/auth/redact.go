package auth

import "regexp"

// credentialHeaderPattern 匹配 `Authorization: Bearer <token>` / `Basic <b64>` 这类
// 「键 + 认证方案 + 令牌」三段式。必须单独处理：通用键值正则会在空格处截断，
// 只抹掉 scheme 而把真正的令牌留下——那等于没脱敏。
var credentialHeaderPattern = regexp.MustCompile(
	`(?i)\b(authorization|proxy-authorization)\b\s*[:=]\s*(basic|bearer|digest|token)?\s*[^\s,;}\]]+`,
)

// credentialLikePattern 匹配错误文本里「键: 值」形式的凭据字段。
//
// 覆盖本系统会出现的几种写法：YAML 的 `password: xxx`、JSON 的 `"password":"xxx"`，
// 以及常见的下划线参数名（access_token / api_key / refresh_token 等）。
// 注意不能只写 `\btoken\b`：下划线属于单词字符，`access_token=` 里 token 前面是 `_`，
// 单词边界不成立，那些值会原样漏进日志。故参数名用 `\w*` 前缀匹配。
var credentialLikePattern = regexp.MustCompile(
	`(?i)("?)\b(\w*(?:password|passwd|pwd|secret|token|key|signature|sig|uuid|pbk|auth)\w*)("?)\s*[:=]\s*("[^"]*"|'[^']*'|[^\s&,;}\]]+)`,
)

// urlUserinfoPattern 匹配 URL 里的 userinfo 段。
// 口令部分必须可选：`https://<token>@host` 这类只有令牌没有冒号的写法同样要遮蔽。
var urlUserinfoPattern = regexp.MustCompile(`://[^/\s@:]+(?::[^/\s@]+)?@`)

// RedactError 在错误文本进入日志或响应前抹掉疑似凭据。
//
// 为什么必须做：兜底分支会把 err 原文写进服务端日志与管理员响应，
// 而出站代理（节点分享链接解析、URL userinfo）与上游地址解析都可能让凭据进入 err。
// 这里做的是**保守脱敏**：宁可多抹掉一些诊断细节，也不让密钥落到日志里；
// 需要完整上下文时按端点 + 服务端其它日志定位。
// err 为 nil 时返回空串。
func RedactError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = urlUserinfoPattern.ReplaceAllString(msg, "://***@")
	// 先处理三段式认证头，再处理通用键值：反过来通用正则会把
	// `Authorization: Bearer <token>` 截成 `Authorization: *** <token>`。
	msg = credentialHeaderPattern.ReplaceAllString(msg, "$1: ***")
	msg = credentialLikePattern.ReplaceAllString(msg, "$1$2$3: ***")
	return msg
}
