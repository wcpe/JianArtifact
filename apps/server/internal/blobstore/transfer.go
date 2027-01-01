package blobstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
)

// Inventory 记录全量检查或迁移结果。问题计数与具体摘要分别供摘要和定位使用。
type Inventory struct {
	Checked, Missing, Corrupt, Orphans, Unreadable, Conflicts, Pending, Copied, Matched int
	Issues                                                                              []string
}

var errCorrupt = errors.New("大小或 SHA-256 不匹配")

func validateObject(store *Store, h string, expected int64) error {
	if store.remote == nil {
		if !hashPattern.MatchString(h) {
			return ErrInvalidHash
		}
		info, err := os.Lstat(store.pathFor(h))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("活动文件类型不安全")
		}
	}
	f, size, err := store.Open(h)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	n, err := io.Copy(sum, f)
	if err != nil {
		return err
	}
	if n != size || expected >= 0 && n != expected || hex.EncodeToString(sum.Sum(nil)) != h {
		return errCorrupt
	}
	return nil
}

// Inspect 只在停机独占锁内运行。先核对整个源和目标冲突，再增量复制，不删除源。
func Inspect(src, dst *Store, refs map[string]int64, apply bool) (Inventory, error) {
	var r Inventory
	all := map[string]bool{}
	for h := range refs {
		all[h] = true
	}
	if err := src.WalkActive(func(h string) error { all[h] = true; return nil }); err != nil {
		return r, fmt.Errorf("枚举源：%w", err)
	}
	hashes := make([]string, 0, len(all))
	for h := range all {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	var pending []string
	for _, h := range hashes {
		expected, ok := refs[h]
		if !ok {
			expected = -1
			r.Orphans++
		}
		r.Checked++
		if err := validateObject(src, h, expected); err != nil {
			switch {
			case errors.Is(err, os.ErrNotExist):
				r.Missing++
			case errors.Is(err, errCorrupt), errors.Is(err, ErrInvalidHash):
				r.Corrupt++
			default:
				r.Unreadable++
			}
			r.Issues = append(r.Issues, fmt.Sprintf("源 %s：%v", h, err))
			continue
		}
		if dst == nil {
			continue
		}
		err := validateObject(dst, h, expected)
		switch {
		case errors.Is(err, os.ErrNotExist):
			pending = append(pending, h)
			r.Pending++
		case err == nil:
			r.Matched++
		default:
			r.Conflicts++
			r.Issues = append(r.Issues, fmt.Sprintf("目标 %s：%v", h, err))
		}
	}
	if len(r.Issues) > 0 {
		return r, errors.New("全量检查发现异常")
	}
	if !apply || dst == nil {
		return r, nil
	}
	for _, h := range pending {
		f, size, err := src.Open(h)
		if err != nil {
			return r, err
		}
		_, _, _, _, err = dst.put(f, false, h)
		_ = f.Close()
		if err != nil {
			return r, fmt.Errorf("迁移 %s：%w", h, err)
		}
		if err = validateObject(dst, h, size); err != nil {
			return r, fmt.Errorf("复核 %s：%w", h, err)
		}
		r.Copied++
		r.Pending--
	}
	return r, nil
}
