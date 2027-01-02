// Package guard 管理节点启动时确定的入口保护策略。
package guard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

type Policy struct {
	Cosign            string      `json:"cosign"`
	Signatures        []Signature `json:"signatures"`
	Pins              []string    `json:"pinRepositories"`
	Curation          []Curation  `json:"curation"`
	ImageRepositories []string    `json:"imageRepositories"`
	Protection        Protection  `json:"protection"`
	Version           int         `json:"version"`
	Requests          Limits      `json:"requests"`
}

func Load(file string) (Policy, error) {
	if file == "" {
		return Policy{}, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return Policy{}, errors.New("安全策略文件不可读")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(b) > 1<<20 {
		return Policy{}, errors.New("读取安全策略失败或文件超过 1 MiB")
	}
	return Parse(b)
}

// 逐层拒绝重复键，避免安全规则被后一个同名字段遮蔽。
func unique(d *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("策略嵌套过深")
	}
	token, e := d.Token()
	if e != nil {
		return e
	}
	if token == nil {
		return errors.New("策略字段不能为 null")
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if token == json.Delim('{') {
			k, e := d.Token()
			if e != nil {
				return e
			}
			key := strings.ToLower(k.(string))
			if seen[key] {
				return errors.New("安全策略存在重复字段")
			}
			seen[key] = true
		}
		if e = unique(d, depth+1); e != nil {
			return e
		}
	}
	_, e = d.Token()
	return e
}

func Parse(data []byte) (Policy, error) {
	var p Policy
	if err := unique(json.NewDecoder(bytes.NewReader(data)), 0); err != nil {
		return p, err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil || d.Decode(new(any)) != io.EOF || p.Version != 1 {
		return Policy{}, errors.New("安全策略应为版本 1 的单个 JSON 对象，请检查类型与字段名")
	}
	for _, name := range p.ImageRepositories {
		if name == "" || strings.TrimSpace(name) != name {
			return Policy{}, errors.New("镜像扫描仓库名无效")
		}
	}
	for _, name := range p.Pins {
		if !validScope(name) {
			return Policy{}, errors.New("摘要保护仓库名称无效")
		}
	}
	if err := p.validateSignatures(); err != nil {
		return Policy{}, err
	}
	if err := p.validateRules(); err != nil {
		return Policy{}, err
	}
	if err := p.Protection.validate(); err != nil {
		return Policy{}, err
	}
	if err := p.Requests.validate(); err != nil {
		return Policy{}, fmt.Errorf("请求预算：%w", err)
	}
	return p, nil
}
