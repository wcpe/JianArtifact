package upstream

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"
)

// allowedMihomoProxyTypes 是允许在受管 Mihomo 配置中使用的代理协议白名单。
// 仅放行节点出站协议，严禁用户注入外部控制器、TUN、规则提供商等顶层配置。
var allowedMihomoProxyTypes = map[string]bool{
	"ss":        true,
	"ssr":       true,
	"vmess":     true,
	"vless":     true,
	"trojan":    true,
	"hysteria":  true,
	"hysteria2": true,
	"tuic":      true,
	"anytls":    true,
	"wireguard": true,
	"ssh":       true,
	"socks5":    true,
	"http":      true,
	"snell":     true,
	"mieru":     true,
	"sudoku":    true,
}

// ParseMihomoConfig 解析用户提交的 Mihomo 节点配置。
// 支持两类输入：
//  1. 常见单节点分享链接：vless://、vmess://、trojan://、ss://、hysteria2://、hy2://、tuic://、anytls://、socks5://、http://、https://
//  2. Clash / Mihomo YAML 节点定义（单节点对象，或包含 proxies 列表的 YAML 片段，默认取首个节点）
//
// 返回标准化后的单节点 map（name 统一改写为 "upstream-node"）与不含密钥的脱敏预览串。
func ParseMihomoConfig(raw string) (map[string]any, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", errors.New("Mihomo 节点配置不能为空")
	}
	if len(trimmed) > 64*1024 {
		return nil, "", errors.New("Mihomo 节点配置过长（上限 64 KiB）")
	}
	var node map[string]any
	var err error
	if isMihomoShareURI(trimmed) {
		node, err = parseMihomoShareURI(trimmed)
	} else {
		node, err = parseMihomoYAMLNode(trimmed)
	}
	if err != nil {
		return nil, "", err
	}
	return validateAndNormalizeMihomoNode(node)
}

func isMihomoShareURI(s string) bool {
	if strings.ContainsAny(s, "\r\n") {
		return false
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{
		"vless://", "vmess://", "trojan://", "ss://",
		"hysteria2://", "hy2://", "tuic://", "anytls://",
		"socks5://", "socks5h://", "http://", "https://",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func parseMihomoYAMLNode(raw string) (map[string]any, error) {
	// 兼容从 Clash 配置里直接复制带 `- ` 列表前缀的单节点片段。
	var list []map[string]any
	if strings.HasPrefix(raw, "-") {
		if err := yaml.Unmarshal([]byte(raw), &list); err == nil && len(list) > 0 {
			return list[0], nil
		}
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("解析 Mihomo YAML 失败：%w", err)
	}
	if len(doc) == 0 {
		return nil, errors.New("Mihomo YAML 节点为空")
	}
	if proxiesVal, ok := doc["proxies"]; ok {
		items, ok := proxiesVal.([]any)
		if !ok || len(items) == 0 {
			return nil, errors.New("Mihomo YAML 中的 proxies 列表为空")
		}
		first, ok := items[0].(map[string]any)
		if !ok {
			return nil, errors.New("Mihomo YAML 中的 proxies 首项格式非法")
		}
		return first, nil
	}
	return doc, nil
}

// allowedMihomoNodeKeys 是允许透传进 mihomo proxies[0] 的节点字段白名单。
//
// 必须白名单而非原样拷贝：`proxies[0]` 的内容会直接进入 mihomo 运行配置，
// 而 dialer-proxy / interface-name / routing-mark / tun 之类字段能改变进程的网络行为，
// 甚至反向借用本机其它接口或代理组。本项目只承诺「把用户给的节点连出去」，
// 不允许通过节点配置扩展出与产品语义无关的能力面。新增协议字段时同步维护此表。
//
// 一致性要求：白名单必须覆盖 `allowedMihomoProxyTypes` 里每种协议的**必需凭据字段**。
// 少一个字段就会构造出「通过校验但缺凭据」的节点，症状是回源全部认证失败、
// 而预览与 YAML 表面看不出原因（#16）。因此两表要成对维护。
var allowedMihomoNodeKeys = map[string]bool{
	"name":   true,
	"type":   true,
	"server": true,
	"port":   true,
	"uuid":   true,
	// username 必须与 password 成对：socks5/http 的认证是「用户名 + 口令」，
	// 只放行 password 会生成「有口令无用户名」的节点，认证必然失败。
	"username":              true,
	"password":              true,
	"cipher":                true,
	"alterId":               true,
	"network":               true,
	"tls":                   true,
	"sni":                   true,
	"servername":            true,
	"alpn":                  true,
	"skip-cert-verify":      true,
	"fingerprint":           true,
	"udp":                   true,
	"flow":                  true,
	"client-fingerprint":    true,
	"reality-opts":          true,
	"ws-opts":               true,
	"grpc-opts":             true,
	"h2-opts":               true,
	"http-opts":             true,
	"plugin":                true,
	"plugin-opts":           true,
	"obfs":                  true,
	"obfs-password":         true,
	"auth":                  true,
	"up":                    true,
	"down":                  true,
	"ports":                 true,
	"congestion-controller": true,
	"udp-relay-mode":        true,
	"reduce-rtt":            true,
	"heartbeat-interval":    true,
	// 以下为各协议必需凭据字段：缺了它们，节点能通过校验却在 mihomo 启动阶段失败。
	"psk":            true, // wireguard / snell
	"private-key":    true, // wireguard / ssh
	"public-key":     true, // wireguard
	"pre-shared-key": true, // wireguard
	"preshared-key":  true,
	"peers":          true, // wireguard
	"reserved":       true, // wireguard
	"mtu":            true, // wireguard
	"allowed-ips":    true,
	"host-key":       true, // ssh：服务器主机密钥校验，缺了 ssh 节点无法完成握手
	"encryption":     true, // vless：parseVLESSURI 会按分享链接写入，不在白名单即被静默剥掉
	"key":            true, // mieru / sudoku 类
}

// allowedMihomoNetworks 是 mihomo 支持的传输层取值白名单。
// 用白名单而不是「只过滤控制字符」：后者仍会放过 mihomo 不认识的取值，
// 节点能通过校验却在启动阶段失败，运维只能去翻子进程日志。
var allowedMihomoNetworks = map[string]bool{
	"tcp":   true,
	"ws":    true,
	"grpc":  true,
	"h2":    true,
	"http":  true,
	"quic":  true,
	"http2": true,
}

// normalizeMihomoNetwork 把用户给的 network 归一为白名单内的小写取值。
// 空值按 tcp 处理（mihomo 的缺省）；不在白名单内返回 false。
func normalizeMihomoNetwork(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "tcp", true
	}
	if !allowedMihomoNetworks[v] {
		return "", false
	}
	return v, true
}

func validateAndNormalizeMihomoNode(in map[string]any) (map[string]any, string, error) {
	if len(in) == 0 {
		return nil, "", errors.New("Mihomo 节点配置为空")
	}
	node := make(map[string]any, len(in)+1)
	for k, v := range in {
		if !allowedMihomoNodeKeys[k] {
			// 静默丢弃而非报错：分享链接常夹带客户端专属字段（如 mihomo 自己导出的
			// dialer-proxy），直接拒绝会让合法订阅无法导入，而保留又会扩权。
			continue
		}
		node[k] = v
	}
	typ := strings.ToLower(strings.TrimSpace(asString(node["type"])))
	if typ == "hy2" {
		typ = "hysteria2"
	}
	if !allowedMihomoProxyTypes[typ] {
		return nil, "", fmt.Errorf("不支持的 Mihomo 节点协议类型 %q", typ)
	}
	node["type"] = typ

	server := strings.TrimSpace(asString(node["server"]))
	if server == "" || !validMihomoServerHost(server) {
		return nil, "", errors.New("Mihomo 节点缺少合法的 server 地址")
	}
	node["server"] = server

	port, ok := asPort(node["port"])
	if !ok {
		return nil, "", errors.New("Mihomo 节点缺少合法的 port（须为 1-65535）")
	}
	node["port"] = port

	// 强制改写节点名为固定受控值，避免任意字符进入代理组引用。
	node["name"] = "upstream-node"

	// network 必须先归一到白名单再进预览：该值来自用户配置，未经校验就拼进预览串时，
	// 一个 `ws\nFORGED-LOG-LINE` 会把伪造行写进审计日志（preview 会经 AuditLog 落库并
	// 原样返回 API），也能把超长值写进审计记录。同时非法 network 本身会让 mihomo 启动失败，
	// 提前归一比让运维去查子进程日志更直接。
	if raw, exists := node["network"]; exists {
		normalized, ok := normalizeMihomoNetwork(asString(raw))
		if !ok {
			return nil, "", fmt.Errorf("不支持的 Mihomo 传输层 network 取值 %q", asString(raw))
		}
		node["network"] = normalized
	}

	// 生成脱敏预览：仅包含协议、服务器、端口与非敏感传输/安全特征，绝不回显密码/UUID/密钥。
	preview := typ + "://" + net.JoinHostPort(server, strconv.Itoa(port))
	var tags []string
	if netType := strings.TrimSpace(asString(node["network"])); netType != "" && netType != "tcp" {
		tags = append(tags, netType)
	}
	if _, hasReality := node["reality-opts"]; hasReality {
		tags = append(tags, "reality")
	} else if tlsEnabled, ok := node["tls"].(bool); ok && tlsEnabled {
		tags = append(tags, "tls")
	}
	if len(tags) > 0 {
		preview += " (" + strings.Join(tags, "+") + ")"
	}
	return node, preview, nil
}

// RenderMihomoRuntimeYAML 生成最小化、沙箱化的 Mihomo 运行配置：
// 仅监听 127.0.0.1:<listenPort>、关闭 allow-lan、不暴露 tun，
// 并绑定随机鉴权凭据，防止宿主机上其它非授权进程借用该本地代理端口。
//
// apiPort > 0 时额外开启 external-controller（仅回环），用于本进程读取
// 流量与连接数做可视化。该端口同样只绑 127.0.0.1，并用独立的随机 secret 保护——
// 它与 mixed-port 的鉴权是两套机制，不能复用同一口令，否则任一处泄露会同时失守。
// apiPort == 0 表示不开启管理 API（纯转发场景，攻击面更小）。
func RenderMihomoRuntimeYAML(node map[string]any, listenPort int, authUser, authPass string, apiPort int, apiSecret string) ([]byte, error) {
	if listenPort < 1 || listenPort > 65535 {
		return nil, errors.New("监听端口非法")
	}
	normalized, _, err := validateAndNormalizeMihomoNode(node)
	if err != nil {
		return nil, err
	}
	cfg := map[string]any{
		"mixed-port":   listenPort,
		"bind-address": "127.0.0.1",
		"allow-lan":    false,
		"mode":         "global",
		"log-level":    "warning",
		"ipv6":         false,
		"authentication": []string{
			authUser + ":" + authPass,
		},
		"proxies": []map[string]any{normalized},
		"proxy-groups": []map[string]any{
			{
				"name":    "GLOBAL",
				"type":    "select",
				"proxies": []string{"upstream-node"},
			},
		},
	}
	if apiPort > 0 {
		if apiSecret == "" {
			return nil, errors.New("开启管理 API 时必须提供 secret")
		}
		cfg["external-controller"] = fmt.Sprintf("127.0.0.1:%d", apiPort)
		cfg["secret"] = apiSecret
	}
	return yaml.Marshal(cfg)
}

func parseMihomoShareURI(raw string) (map[string]any, error) {
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "vless://"):
		return parseVLESSURI(raw)
	case strings.HasPrefix(lower, "vmess://"):
		return parseVMessURI(raw)
	case strings.HasPrefix(lower, "trojan://"):
		return parseTrojanURI(raw)
	case strings.HasPrefix(lower, "ss://"):
		return parseShadowsocksURI(raw)
	case strings.HasPrefix(lower, "hysteria2://"), strings.HasPrefix(lower, "hy2://"):
		return parseHysteria2URI(raw)
	case strings.HasPrefix(lower, "tuic://"):
		return parseTUICURI(raw)
	case strings.HasPrefix(lower, "anytls://"):
		return parseAnyTLSURI(raw)
	case strings.HasPrefix(lower, "socks5://"), strings.HasPrefix(lower, "socks5h://"):
		return parseBasicProxyURI("socks5", raw)
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return parseBasicProxyURI("http", raw)
	default:
		return nil, errors.New("不支持的分享链接协议")
	}
}

func parseVLESSURI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User == nil || u.User.Username() == "" {
		return nil, errors.New("VLESS 链接格式非法")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("VLESS 端口非法")
	}
	q := u.Query()
	node := map[string]any{
		"type":   "vless",
		"server": u.Hostname(),
		"port":   port,
		"uuid":   u.User.Username(),
		"udp":    true,
	}
	if flow := strings.TrimSpace(q.Get("flow")); flow != "" {
		node["flow"] = flow
	}
	if enc := strings.TrimSpace(q.Get("encryption")); enc != "" && enc != "none" {
		node["encryption"] = enc
	}
	security := strings.ToLower(strings.TrimSpace(q.Get("security")))
	switch security {
	case "tls":
		node["tls"] = true
	case "reality":
		node["tls"] = true
		reality := map[string]any{}
		if pbk := strings.TrimSpace(q.Get("pbk")); pbk != "" {
			reality["public-key"] = pbk
		}
		if sid := strings.TrimSpace(q.Get("sid")); sid != "" {
			reality["short-id"] = sid
		}
		if len(reality) > 0 {
			node["reality-opts"] = reality
		}
	}
	if sni := firstNonEmpty(q.Get("sni"), q.Get("servername")); sni != "" {
		node["servername"] = sni
	}
	if fp := strings.TrimSpace(q.Get("fp")); fp != "" {
		node["client-fingerprint"] = fp
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		node["alpn"] = alpn
	}
	if isTruthy(q.Get("allowInsecure")) || isTruthy(q.Get("insecure")) {
		node["skip-cert-verify"] = true
	}
	applyURITransport(node, q)
	return node, nil
}

func parseVMessURI(raw string) (map[string]any, error) {
	encoded := strings.TrimSpace(raw[len("vmess://"):])
	if idx := strings.IndexByte(encoded, '#'); idx >= 0 {
		encoded = encoded[:idx]
	}
	decoded, err := decodeFlexibleBase64(encoded)
	if err != nil {
		return nil, errors.New("VMess 链接 Base64 解码失败")
	}
	var payload map[string]any
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return nil, errors.New("VMess 链接 JSON 格式非法")
	}
	server := strings.TrimSpace(asString(payload["add"]))
	port, ok := asPort(payload["port"])
	uuid := strings.TrimSpace(asString(payload["id"]))
	if server == "" || !ok || uuid == "" {
		return nil, errors.New("VMess 链接缺少服务器、端口或 UUID")
	}
	aid, _ := asInt(payload["aid"])
	cipher := strings.TrimSpace(asString(payload["scy"]))
	if cipher == "" {
		cipher = "auto"
	}
	node := map[string]any{
		"type":    "vmess",
		"server":  server,
		"port":    port,
		"uuid":    uuid,
		"alterId": aid,
		"cipher":  cipher,
		"udp":     true,
	}
	if strings.EqualFold(strings.TrimSpace(asString(payload["tls"])), "tls") {
		node["tls"] = true
	}
	if sni := firstNonEmpty(asString(payload["sni"]), asString(payload["host"])); sni != "" {
		node["servername"] = sni
	}
	if fp := strings.TrimSpace(asString(payload["fp"])); fp != "" {
		node["client-fingerprint"] = fp
	}
	if alpn := splitCSV(asString(payload["alpn"])); len(alpn) > 0 {
		node["alpn"] = alpn
	}
	if isTruthy(asString(payload["skip-cert-verify"])) {
		node["skip-cert-verify"] = true
	}
	netType := strings.ToLower(strings.TrimSpace(asString(payload["net"])))
	host := strings.TrimSpace(asString(payload["host"]))
	path := strings.TrimSpace(asString(payload["path"]))
	switch netType {
	case "ws":
		node["network"] = "ws"
		wsOpts := map[string]any{}
		if path != "" {
			wsOpts["path"] = path
		}
		if host != "" {
			wsOpts["headers"] = map[string]string{"Host": host}
		}
		if len(wsOpts) > 0 {
			node["ws-opts"] = wsOpts
		}
	case "grpc":
		node["network"] = "grpc"
		if path != "" {
			node["grpc-opts"] = map[string]any{"grpc-service-name": path}
		}
	case "h2":
		node["network"] = "h2"
		h2Opts := map[string]any{}
		if path != "" {
			h2Opts["path"] = path
		}
		if host != "" {
			h2Opts["host"] = []string{host}
		}
		if len(h2Opts) > 0 {
			node["h2-opts"] = h2Opts
		}
	}
	return node, nil
}

func parseTrojanURI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User == nil || u.User.Username() == "" {
		return nil, errors.New("Trojan 链接格式非法")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("Trojan 端口非法")
	}
	q := u.Query()
	node := map[string]any{
		"type":     "trojan",
		"server":   u.Hostname(),
		"port":     port,
		"password": u.User.Username(),
		"udp":      true,
	}
	if sni := firstNonEmpty(q.Get("sni"), q.Get("peer")); sni != "" {
		node["sni"] = sni
	}
	if fp := strings.TrimSpace(q.Get("fp")); fp != "" {
		node["client-fingerprint"] = fp
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		node["alpn"] = alpn
	}
	if isTruthy(q.Get("allowInsecure")) || isTruthy(q.Get("insecure")) {
		node["skip-cert-verify"] = true
	}
	applyURITransport(node, q)
	return node, nil
}

func parseShadowsocksURI(raw string) (map[string]any, error) {
	body := raw[len("ss://"):]
	if idx := strings.IndexByte(body, '#'); idx >= 0 {
		body = body[:idx]
	}
	var query url.Values
	if idx := strings.IndexByte(body, '?'); idx >= 0 {
		q, err := url.ParseQuery(body[idx+1:])
		if err != nil {
			return nil, errors.New("Shadowsocks 链接查询参数非法")
		}
		query = q
		body = body[:idx]
	}
	var method, password, server string
	var port int
	if at := strings.LastIndexByte(body, '@'); at >= 0 {
		userPart := body[:at]
		hostPort := body[at+1:]
		if unesc, err := url.PathUnescape(userPart); err == nil {
			userPart = unesc
		}
		if decoded, err := decodeFlexibleBase64(userPart); err == nil && strings.Contains(string(decoded), ":") {
			userPart = string(decoded)
		}
		m, p, ok := strings.Cut(userPart, ":")
		if !ok || m == "" || p == "" {
			return nil, errors.New("Shadowsocks 链接加密方式或密码缺失")
		}
		method, password = m, p
		h, portStr, err := net.SplitHostPort(hostPort)
		if err != nil {
			return nil, errors.New("Shadowsocks 服务器地址格式非法")
		}
		pNum, err := strconv.Atoi(portStr)
		if err != nil || pNum < 1 || pNum > 65535 {
			return nil, errors.New("Shadowsocks 端口非法")
		}
		server, port = h, pNum
	} else {
		decoded, err := decodeFlexibleBase64(body)
		if err != nil {
			return nil, errors.New("Shadowsocks 链接解码失败")
		}
		full := string(decoded)
		at = strings.LastIndexByte(full, '@')
		if at < 0 {
			return nil, errors.New("Shadowsocks 链接格式非法")
		}
		m, p, ok := strings.Cut(full[:at], ":")
		if !ok || m == "" || p == "" {
			return nil, errors.New("Shadowsocks 链接加密方式或密码缺失")
		}
		h, portStr, err := net.SplitHostPort(full[at+1:])
		if err != nil {
			return nil, errors.New("Shadowsocks 服务器地址格式非法")
		}
		pNum, err := strconv.Atoi(portStr)
		if err != nil || pNum < 1 || pNum > 65535 {
			return nil, errors.New("Shadowsocks 端口非法")
		}
		method, password, server, port = m, p, h, pNum
	}
	node := map[string]any{
		"type":     "ss",
		"server":   server,
		"port":     port,
		"cipher":   method,
		"password": password,
		"udp":      true,
	}
	if pluginRaw := strings.TrimSpace(query.Get("plugin")); pluginRaw != "" {
		parts := strings.Split(pluginRaw, ";")
		pluginName := strings.TrimSpace(parts[0])
		if pluginName == "simple-obfs" || pluginName == "obfs-local" {
			pluginName = "obfs"
		}
		if pluginName != "" {
			node["plugin"] = pluginName
			opts := map[string]any{}
			for _, kv := range parts[1:] {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					if strings.TrimSpace(kv) == "tls" {
						opts["tls"] = true
					}
					continue
				}
				switch k {
				case "obfs":
					opts["mode"] = v
				case "obfs-host":
					opts["host"] = v
				default:
					opts[k] = v
				}
			}
			if len(opts) > 0 {
				node["plugin-opts"] = opts
			}
		}
	}
	return node, nil
}

func parseHysteria2URI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User == nil {
		return nil, errors.New("Hysteria2 链接格式非法")
	}
	password := u.User.Username()
	if pwd, hasPwd := u.User.Password(); hasPwd {
		password = password + ":" + pwd
	}
	if password == "" {
		return nil, errors.New("Hysteria2 缺少认证凭据")
	}
	port := 443
	if u.Port() != "" {
		p, convErr := strconv.Atoi(u.Port())
		if convErr != nil || p < 1 || p > 65535 {
			return nil, errors.New("Hysteria2 端口非法")
		}
		port = p
	}
	q := u.Query()
	node := map[string]any{
		"type":     "hysteria2",
		"server":   u.Hostname(),
		"port":     port,
		"password": password,
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		node["sni"] = sni
	}
	if obfs := strings.TrimSpace(q.Get("obfs")); obfs != "" {
		node["obfs"] = obfs
		if obfsPwd := strings.TrimSpace(q.Get("obfs-password")); obfsPwd != "" {
			node["obfs-password"] = obfsPwd
		}
	}
	if pin := strings.TrimSpace(q.Get("pinSHA256")); pin != "" {
		node["fingerprint"] = pin
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		node["alpn"] = alpn
	}
	if isTruthy(q.Get("insecure")) || isTruthy(q.Get("allowInsecure")) {
		node["skip-cert-verify"] = true
	}
	return node, nil
}

func parseTUICURI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User == nil {
		return nil, errors.New("TUIC 链接格式非法")
	}
	uuid := u.User.Username()
	password, _ := u.User.Password()
	if uuid == "" {
		return nil, errors.New("TUIC 缺少 UUID")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("TUIC 端口非法")
	}
	q := u.Query()
	node := map[string]any{
		"type":     "tuic",
		"server":   u.Hostname(),
		"port":     port,
		"uuid":     uuid,
		"password": password,
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		node["sni"] = sni
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		node["alpn"] = alpn
	}
	if cc := strings.TrimSpace(q.Get("congestion_control")); cc != "" {
		node["congestion-controller"] = cc
	}
	if mode := strings.TrimSpace(q.Get("udp_relay_mode")); mode != "" {
		node["udp-relay-mode"] = mode
	}
	if isTruthy(q.Get("allow_insecure")) || isTruthy(q.Get("insecure")) {
		node["skip-cert-verify"] = true
	}
	return node, nil
}

func parseAnyTLSURI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User == nil || u.User.Username() == "" {
		return nil, errors.New("AnyTLS 链接格式非法")
	}
	port := 443
	if u.Port() != "" {
		p, convErr := strconv.Atoi(u.Port())
		if convErr != nil || p < 1 || p > 65535 {
			return nil, errors.New("AnyTLS 端口非法")
		}
		port = p
	}
	q := u.Query()
	node := map[string]any{
		"type":     "anytls",
		"server":   u.Hostname(),
		"port":     port,
		"password": u.User.Username(),
		"udp":      true,
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		node["sni"] = sni
	}
	if fp := strings.TrimSpace(q.Get("fp")); fp != "" {
		node["client-fingerprint"] = fp
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		node["alpn"] = alpn
	}
	if isTruthy(q.Get("insecure")) || isTruthy(q.Get("allowInsecure")) {
		node["skip-cert-verify"] = true
	}
	return node, nil
}

func parseBasicProxyURI(kind, raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("代理链接格式非法")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		if kind == "http" && strings.EqualFold(u.Scheme, "https") {
			port = 443
		} else if kind == "http" {
			port = 80
		} else {
			return nil, errors.New("代理端口非法")
		}
	}
	node := map[string]any{
		"type":   kind,
		"server": u.Hostname(),
		"port":   port,
	}
	if kind == "http" && strings.EqualFold(u.Scheme, "https") {
		node["tls"] = true
	}
	if u.User != nil {
		if user := u.User.Username(); user != "" {
			node["username"] = user
		}
		if pass, ok := u.User.Password(); ok && pass != "" {
			node["password"] = pass
		}
	}
	return node, nil
}

func applyURITransport(node map[string]any, q url.Values) {
	netType := strings.ToLower(strings.TrimSpace(q.Get("type")))
	switch netType {
	case "ws":
		node["network"] = "ws"
		wsOpts := map[string]any{}
		if p := strings.TrimSpace(q.Get("path")); p != "" {
			wsOpts["path"] = p
		}
		if host := strings.TrimSpace(q.Get("host")); host != "" {
			wsOpts["headers"] = map[string]string{"Host": host}
		}
		if len(wsOpts) > 0 {
			node["ws-opts"] = wsOpts
		}
	case "grpc":
		node["network"] = "grpc"
		if svc := strings.TrimSpace(q.Get("serviceName")); svc != "" {
			node["grpc-opts"] = map[string]any{"grpc-service-name": svc}
		}
	case "h2", "http":
		node["network"] = "h2"
		h2Opts := map[string]any{}
		if p := strings.TrimSpace(q.Get("path")); p != "" {
			h2Opts["path"] = p
		}
		if host := strings.TrimSpace(q.Get("host")); host != "" {
			h2Opts["host"] = []string{host}
		}
		if len(h2Opts) > 0 {
			node["h2-opts"] = h2Opts
		}
	}
}

func decodeFlexibleBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("base64 decode failed")
}

// validMihomoServerHost 校验节点 server 字段的字符合法性。
//
// 只接受主机名/IPv4/IPv6 字面量所需的字符：除了排除路径与 userinfo 分隔符，
// 还必须拦住控制字符（\x00、\x1b 等）——该字段会进入 config.yaml 并出现在
// 节点预览（endpointPreview）里，而预览会写进审计日志，控制字符可被用来做日志注入。
func validMihomoServerHost(server string) bool {
	if server == "" || len(server) > 255 {
		return false
	}
	for _, r := range server {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '-' || r == ':' || r == '_' || r == '[' || r == ']':
		default:
			return false
		}
	}
	return true
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return ""
	}
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case uint64:
		return int(t), true
	case float64:
		return int(t), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		return n, err == nil
	default:
		return 0, false
	}
}

func asPort(v any) (int, bool) {
	p, ok := asInt(v)
	return p, ok && p >= 1 && p <= 65535
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
