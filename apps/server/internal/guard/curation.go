package guard

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"strings"
	"time"
)

type Curation struct {
	Repository       string               `json:"repository"`
	Mode             string               `json:"mode"`
	Allow            []string             `json:"allow"`
	Deny             []string             `json:"deny"`
	Namespaces       []string             `json:"namespaces"`
	MinimumAge       int64                `json:"minimumAgeSeconds"`
	Published        map[string]time.Time `json:"published"`
	RejectVulnerable bool                 `json:"rejectVulnerable"`
}

func validScope(repo string) bool {
	return repo == "*" || repo != "" && strings.TrimSpace(repo) == repo && repo != "." && repo != ".." && !strings.ContainsAny(repo, "/\\*\r\n\t")
}
func (p Policy) validateRules() error {
	owners := map[string]string{}
	for _, rule := range p.Curation {
		if !validScope(rule.Repository) || rule.Mode != "enforce" && rule.Mode != "audit" || rule.MinimumAge < 0 || rule.MinimumAge > 315360000 {
			return errors.New("内容治理仓库、模式或年龄设置无效")
		}
		for _, group := range [][]string{rule.Allow, rule.Deny, rule.Namespaces} {
			for _, prefix := range group {
				if prefix == "." || !fs.ValidPath(prefix) || strings.ContainsAny(prefix, "\\\r\n\x00") {
					return errors.New("治理路径须为规范相对路径")
				}
			}
		}
		for _, prefix := range rule.Namespaces {
			if rule.Repository == "*" || owners[prefix] != "" && owners[prefix] != rule.Repository {
				return errors.New("命名空间归属冲突")
			}
			owners[prefix] = rule.Repository
		}
		for digest, stamp := range rule.Published {
			if _, err := hex.DecodeString(digest); err != nil || len(digest) != 64 || digest != strings.ToLower(digest) || stamp.IsZero() {
				return errors.New("发布事实必须按 SHA-256 和时间声明")
			}
		}
	}
	return nil
}

func PrefixMatch(prefixes []string, path string) bool {
	for _, s := range prefixes {
		if path == s || strings.HasPrefix(path, s+"/") {
			return true
		}
	}
	return false
}
