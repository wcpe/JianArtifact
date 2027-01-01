// Package catalog 定义持久化索引和查询共用的路径解析与版本精度规则。
package catalog

import (
	"encoding/binary"
	"strconv"
	"strings"
)

const (
	PackageKindMaven        = "maven"
	PackageKindNpm          = "npm"
	PackageKindFile         = "file"
	precisionRankExact      = 0
	precisionRankPrerelease = 1
	precisionRankSubstring  = 2
	precisionRankNone       = 3
)

// asciiLower 只折叠 ASCII 的 A-Z。
//
// 精度比较必须与 SQLite LIKE 的默认大小写行为一致（规格 §3.4）：LIKE 只折叠 ASCII，因此这里
// 不能用 strings.ToLower / EqualFold 的 Unicode 折叠——那会让 Go 侧判定比 SQL 更宽松，出现
// 「SQL 未命中却被算作命中」的错位。逐字节处理对 UTF-8 安全：多字节序列的每个字节都 >= 0x80，
// 不会被改写。
func asciiLower(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// startsWithDigit 报告 s 是否以 ASCII 数字起首（规格 §3.2 的版本段判定条件 `^[0-9]`）。
func startsWithDigit(s string) bool {
	return s != "" && s[0] >= '0' && s[0] <= '9'
}

// Coordinates 是一条 path 解析出的包坐标（规格 §3.2）。
//
// 解析受仓库 format **门控**：只有 maven / npm 两种格式启用对应规则，其余格式（raw 等）
// 一律降级——宁可少聚合，也不把 docs/a/b/c 误判成 a:b:c（规格 §6 的取舍）。
type Coordinates struct {
	Kind       string // maven / npm / file（file = 未解析出坐标的降级条目）
	Coordinate string // 展示坐标：maven 为 group:artifact，npm 为包名；降级时为空
	Version    string // 版本段；空表示未版本化（npm packument 等）
	// AtPackageRoot 标记该 path 本身就是包根（npm packument），供 fileKind 归类使用。
	AtPackageRoot bool
}

// HasPackage 报告是否解析出了包坐标（降级条目为 false）。
func (c Coordinates) HasPackage() bool { return c.Kind != PackageKindFile }

// ParseCoordinates 按仓库格式解析一条 path 的包坐标（规格 §3.2）。
// 解析不出坐标时返回 Kind=PackageKindFile 的零值结果，调用方据此降级为文件级条目。
func ParseCoordinates(format, path string) Coordinates {
	segs := strings.Split(path, "/")
	switch format {
	case PackageKindMaven:
		if c, ok := parseMavenCoordinates(segs); ok {
			return c
		}
	case PackageKindNpm:
		if c, ok := parseNpmCoordinates(segs); ok {
			return c
		}
	}
	return Coordinates{Kind: PackageKindFile}
}

// parseMavenCoordinates 解析 Maven 的 group/artifact/version/file（规格 §3.2）。
//
// 判定条件：段数 >= 4 **且** 倒数第二段（版本目录段）以数字起首。只取末三段，因此深层 group
// （com/example/sub/module/...）不需要任何特判。
// 不满足条件的（如 n == 3 的 group/artifact/file 扁平发布）返回 false → 降级。
func parseMavenCoordinates(segs []string) (Coordinates, bool) {
	n := len(segs)
	if n < 4 {
		return Coordinates{}, false
	}
	version := segs[n-2]
	artifact := segs[n-3]
	// group 是 artifact 之前的全部段（Go 切片上界取 n-3，即"去掉末三段"）。
	groupSegs := segs[:n-3]
	if !startsWithDigit(version) || artifact == "" || len(groupSegs) == 0 {
		return Coordinates{}, false
	}
	group := strings.Join(groupSegs, ".")
	if group == "" {
		return Coordinates{}, false
	}
	return Coordinates{
		Kind:       PackageKindMaven,
		Coordinate: group + ":" + artifact,
		Version:    version,
	}, true
}

// parseNpmCoordinates 解析 npm 的三种形态（规格 §3.2）：
//
//	@scope/pkg                     scoped packument（版本为空）
//	@scope/pkg/<version>/...       scoped 版本目录
//	pkg                            unscoped packument（版本为空）
//	pkg/<version>/...              unscoped 版本目录
//	pkg/-/pkg-<version>.tgz        unscoped tarball（版本从文件名剥离）
//
// 作用域与普通 tarball 均由文件名剥离版本，packument 本身不带版本。
func parseNpmCoordinates(segs []string) (Coordinates, bool) {
	if len(segs) == 0 || segs[0] == "" {
		return Coordinates{}, false
	}
	if strings.HasPrefix(segs[0], "@") {
		if len(segs) < 2 || segs[1] == "" {
			return Coordinates{}, false // 只有 scope 段，构不成包名
		}
		c := Coordinates{Kind: PackageKindNpm, Coordinate: segs[0] + "/" + segs[1]}
		switch {
		case len(segs) == 2:
			c.AtPackageRoot = true
		case segs[2] == "-" && len(segs) > 3:
			c.Version = npmTarballVersion(segs[len(segs)-1], segs[1])
		case startsWithDigit(segs[2]):
			c.Version = segs[2]
		}
		return c, true
	}
	c := Coordinates{Kind: PackageKindNpm, Coordinate: segs[0]}
	switch {
	case len(segs) == 1:
		c.AtPackageRoot = true
	case segs[1] == "-":
		// tarball 形态：版本不在独立路径段里，从文件名剥离。
		c.Version = npmTarballVersion(segs[len(segs)-1], segs[0])
	case startsWithDigit(segs[1]):
		c.Version = segs[1]
	}
	return c, true
}

// npmTarballVersion 从 tarball 文件名 `<pkg>-<version>.tgz` 剥离版本（规格 §3.2）。
// 剥离失败（后缀或前缀不匹配）返回空串，条目归入包根的「未版本化」组而不是被丢弃。
func npmTarballVersion(name, pkg string) string {
	rest, ok := strings.CutSuffix(name, ".tgz")
	if !ok {
		return ""
	}
	prefix := pkg + "-"
	if !strings.HasPrefix(rest, prefix) {
		return ""
	}
	return strings.TrimPrefix(rest, prefix)
}

func Rank(terms []string, version string) int {
	if version == "" {
		return precisionRankNone
	}
	v := asciiLower(version)
	best := precisionRankNone
	for _, t := range terms {
		tt := asciiLower(t)
		if tt == "" {
			continue
		}
		switch {
		case v == tt:
			// 已是最高精度，无需再看其它关键词。
			return precisionRankExact
		case strings.HasPrefix(v, tt):
			rest := v[len(tt):]
			if rest != "" && (rest[0] == '-' || rest[0] == '+') {
				if best > precisionRankPrerelease {
					best = precisionRankPrerelease
				}
			} else if best > precisionRankSubstring {
				// 是前缀但不是预发布标记（如 1.17.12.1 的 `.1`）：纯子串巧合。
				best = precisionRankSubstring
			}
		case strings.Contains(v, tt):
			if best > precisionRankSubstring {
				best = precisionRankSubstring
			}
		}
	}
	return best
}

// versionVector 把版本串切成数字向量（规格 §3.5）：按 `.` / `-` / `+` 分段，遇到非数字段即停。
//
//	1.17.12                  → [1 17 12]
//	1.17.12-rc1              → [1 17 12]
//	1.17.12+build.7          → [1 17 12]
//	1.17.12-20240101.1-3     → [1 17 12 20240101 1 3]
//	latest                   → 空向量（等价于全 0）
//
// 这是"足够好"的数字比较，不是严格 semver 语义（规格 §2.3 明确不做）。
//
// 已知边界：单段超出 int64 范围时 ParseInt 失败，向量在该段处**截断**（例如纳秒时间戳段
// `20240101120000000000` 会把 `1.20240101120000000000` 退化成 [1]），排序退化为「只比较
// 前缀」，不会 panic、也不会乱序。大数版本串（时间戳式版本）因此可能并列，由 SortSearchPackages
// 的后两级键（updated_at、坐标）兜底出确定顺序。要真正支持这类版本，应改成「先比段长、
// 再比数值」，而不是加宽位宽（位宽总有下一个边界）。
func Vector(version string) []int64 {
	if version == "" {
		return nil
	}
	var out []int64
	for _, seg := range strings.FieldsFunc(version, func(r rune) bool {
		return r == '.' || r == '-' || r == '+'
	}) {
		n, err := strconv.ParseInt(seg, 10, 64)
		if err != nil {
			break // 非数字段：向量到此为止
		}
		out = append(out, n)
	}
	return out
}

// compareVersionVectors 逐位数值比较两个版本向量（缺失位视为 0），返回 -1 / 0 / 1。

// Score 为 SQLite MAX 构造按字节可比较的排序键。无版本信号时只比较时间与坐标。
// 数字段按大端编码并去掉尾零，令 1.2 与 1.2.0 在版本向量排序中等价。
func Score(terms []string, v string) []byte {
	rank := Rank(terms, v)
	key := []byte{byte(precisionRankNone - rank)}
	if rank == precisionRankNone {
		return key
	}
	parts := Vector(v)
	for len(parts) > 0 && parts[len(parts)-1] == 0 {
		parts = parts[:len(parts)-1]
	}
	for _, n := range parts {
		key = binary.BigEndian.AppendUint64(key, uint64(n))
	}
	return key
}
