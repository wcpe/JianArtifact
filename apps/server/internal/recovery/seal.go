// Package recovery 管理库外的停机封存、目标挑战和单次转移证明。文件不随数据库快照搬迁。
package recovery

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

var ErrProof = errors.New("恢复需要与当前备份、节点和安全状态一致的库外封存证明")

// Ticket 的 Target 是目标独立生成的节点标识，Nonce 每次导入重新生成。
type Ticket struct {
	Target, Nonce, RestoreID, PackageID, DatabaseSHA256, StateSHA256 string
	Source                                                           string
	Epoch, Watermark, Deadline                                       int64
}
type transfer struct {
	Ticket               Ticket
	Fence, Authorization string
	Signature            []byte
}
type Store struct{ Dir string }

func New(dataDir string) Store { return Store{filepath.Join(dataDir, "recovery")} }

func (s Store) ensure() error {
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(s.Dir)
	if err != nil || !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return ErrProof
	}
	return nil
}
func (s Store) read(name string) ([]byte, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	path := filepath.Join(s.Dir, name)
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > 16384 {
		return nil, ErrProof
	}
	return os.ReadFile(path)
}

// 独占创建，崩溃残留的半个文件按无效证明处理，绝不覆盖后重签。
func (s Store) create(name string, b []byte) error {
	if err := s.ensure(); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(s.Dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
func randomID() string     { var b [32]byte; _, _ = rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func Hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func Digest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s Store) InitSource() error {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	if err = s.create("source.key", key.Seed()); err != nil {
		return err
	}
	return s.create("source.pub", pub)
}

func (s Store) CheckSource() error {
	if _, err := s.read("sealed.json"); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errors.New("当前源节点已经封存，禁止启动或换目标签发")
}

func validID(id string) bool { b, err := hex.DecodeString(id); return err == nil && len(b) == 32 }
func (s Store) NewTicket(t Ticket) (Ticket, error) {
	pub, err := s.read("trusted.pub")
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return t, ErrProof
	}
	target, err := s.read("target.id")
	if errors.Is(err, os.ErrNotExist) {
		target = []byte(randomID())
		err = s.create("target.id", target)
	}
	if err != nil || !validID(string(target)) {
		return t, ErrProof
	}
	t.Source = Hash(pub)
	t.Target = string(target)
	t.Nonce = randomID()
	t.Deadline = time.Now().Add(24 * time.Hour).Unix()
	b, err := json.Marshal(t)
	if err != nil {
		return t, err
	}
	if err = s.create("challenge.json", b); err != nil {
		return t, err
	}
	return t, nil
}

func (t Ticket) valid() bool {
	now := time.Now().Unix()
	return validID(t.Target) && validID(t.Source) && validID(t.Nonce) &&
		validID(t.DatabaseSHA256) && validID(t.StateSHA256) &&
		t.RestoreID != "" && t.PackageID != "" && t.Epoch >= 0 && t.Watermark >= 0 &&
		t.Deadline > now && t.Deadline <= now+86400
}
func (p transfer) payload() []byte {
	p.Signature = nil
	b, _ := json.Marshal(p)
	return append([]byte("jianartifact:sealed-transfer:v1\n"), b...)
}

// Seal 必须在服务已排空并持有进程锁时调用。先持久封存，才能对外复制授权。
func (s Store) Seal(state string, epoch, watermark int64, verifyBundle func(Ticket) error) error {
	b, err := s.read("challenge.json")
	var t Ticket
	if err != nil || json.Unmarshal(b, &t) != nil || !t.valid() || t.StateSHA256 != state || t.Epoch != epoch || t.Watermark != watermark {
		return ErrProof
	}
	if verifyBundle == nil || verifyBundle(t) != nil {
		return ErrProof
	}
	seed, err := s.read("source.key")
	if err != nil || len(seed) != ed25519.SeedSize {
		return ErrProof
	}
	key := ed25519.NewKeyFromSeed(seed)
	if t.Source != Hash(key.Public().(ed25519.PublicKey)) {
		return ErrProof
	}
	p := transfer{Ticket: t, Fence: randomID(), Authorization: randomID()}
	p.Signature = ed25519.Sign(key, p.payload())
	out, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.create("sealed.json", out)
}

// Verify 从受限目录重新读取可信根和目标挑战，不采信备份包或请求中的验签材料。
func (s Store) Verify(id string, epoch, watermark int64) (Ticket, error) {
	var t Ticket
	var p transfer
	b, err := s.read("challenge.json")
	if err != nil || json.Unmarshal(b, &t) != nil || !t.valid() || t.RestoreID != id || t.Epoch != epoch || t.Watermark != watermark {
		return Ticket{}, ErrProof
	}
	pub, err := s.read("trusted.pub")
	if err != nil || len(pub) != ed25519.PublicKeySize || t.Source != Hash(pub) {
		return Ticket{}, ErrProof
	}
	target, err := s.read("target.id")
	if err != nil || !bytes.Equal(target, []byte(t.Target)) {
		return Ticket{}, ErrProof
	}
	b, err = s.read("transfer.json")
	if err != nil || json.Unmarshal(b, &p) != nil || p.Ticket != t || !validID(p.Fence) || !validID(p.Authorization) || !ed25519.Verify(pub, p.payload(), p.Signature) {
		return Ticket{}, ErrProof
	}
	if _, err = s.read("used-" + t.Nonce); !errors.Is(err, os.ErrNotExist) {
		return Ticket{}, ErrProof
	}
	return t, nil
}

func (s Store) Consume(t Ticket) error {
	if !t.valid() {
		return ErrProof
	}
	if err := s.create("used-"+t.Nonce, []byte(fmt.Sprint(t.Epoch+1))); err != nil {
		return ErrProof
	}
	return nil
}
