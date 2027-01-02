package guard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Signature 只接受节点运维提供的本机公钥和证据目录。
type Signature struct {
	Repository string `json:"repository"`
	PublicKey  string `json:"publicKey"`
	Directory  string `json:"directory"`
	Registry   string `json:"registry"`
}

func regular(name string) bool {
	info, e := os.Lstat(name)
	return e == nil && filepath.IsAbs(name) && info.Mode().IsRegular()
}
func (p Policy) validateSignatures() error {
	if len(p.Signatures) == 0 && p.Cosign == "" {
		return nil
	}
	if len(p.Signatures) == 0 || !regular(p.Cosign) {
		return errors.New("验签需要本机 cosign 可执行文件和仓库规则")
	}
	names := map[string]bool{}
	for _, rule := range p.Signatures {
		info, err := os.Lstat(rule.Directory)
		if !validScope(rule.Repository) || rule.Repository == "*" || names[rule.Repository] || !regular(rule.PublicKey) || !filepath.IsAbs(rule.Directory) || err != nil || !info.IsDir() || strings.ContainsAny(rule.Registry, " \r\n@?#") || strings.Contains(rule.Registry, "://") || strings.HasSuffix(rule.Registry, "/") {
			return errors.New("签名策略的仓库、公钥、镜像来源或证据目录无效")
		}
		names[rule.Repository] = true
	}
	return nil
}

// EvidenceName 按物理仓库、规范路径和完整摘要选择管理员预置的离线证据。
func EvidenceName(repo, path, digest string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(repo+"\x00"+path+"\x00"+digest)))
}

var ErrSignature = errors.New("上游签名验证失败")

func readEvidence(name string) ([]byte, error) {
	if !regular(name) {
		return nil, ErrSignature
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, ErrSignature
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(b) == 0 || len(b) > 1<<20 {
		return nil, ErrSignature
	}
	return b, nil
}

func (s Signature) Verify(ctx context.Context, tool, path, digest, file, image string) error {
	if b, e := hex.DecodeString(digest); e != nil || len(b) != 32 {
		return ErrSignature
	}
	base := filepath.Join(s.Directory, EvidenceName(s.Repository, path, digest))
	bundle, err := readEvidence(base + ".sigstore.json")
	if err != nil {
		return err
	}
	key, err := readEvidence(s.PublicKey)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "cosign-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	pub := filepath.Join(dir, "key.pem")
	proof := filepath.Join(dir, "bundle.json")
	if os.WriteFile(pub, key, 0600) != nil || os.WriteFile(proof, bundle, 0600) != nil {
		return ErrSignature
	}
	if image != "" {
		payload, e := readEvidence(base + ".payload")
		if e != nil {
			return e
		}
		var claim struct {
			Critical struct {
				Type  string
				Image struct {
					Digest string `json:"docker-manifest-digest"`
				}
				Identity struct {
					Reference string `json:"docker-reference"`
				}
			}
		}
		if s.Registry == "" || json.Unmarshal(payload, &claim) != nil || claim.Critical.Type != "cosign container image signature" || claim.Critical.Image.Digest != "sha256:"+digest || claim.Critical.Identity.Reference != s.Registry+"/"+image {
			return ErrSignature
		}
		file = filepath.Join(dir, "manifest.payload")
		if os.WriteFile(file, payload, 0600) != nil {
			return ErrSignature
		}
	}
	// 私有离线信任模型仅信任指定公钥，不使用公共日志或外部身份根。
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, "verify-blob", "--offline", "--key", pub, "--bundle", proof, "--rekor-threshold=0", file)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "TEMP=" + dir, "TMP=" + dir}
	if err = cmd.Run(); err != nil {
		return ErrSignature
	}
	return nil
}
