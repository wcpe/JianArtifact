package recovery

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Arm 在替换数据库前落盘。只有此次启动完成隔离和失效处理后，才允许接收确认。
func (s Store) Arm(t Ticket) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return s.create("applying.json", b)
}
func (s Store) Activated(t Ticket) error {
	b, err := s.read("applying.json")
	var got Ticket
	if err != nil || json.Unmarshal(b, &got) != nil || got != t {
		return ErrProof
	}
	return os.Rename(filepath.Join(s.Dir, "applying.json"), filepath.Join(s.Dir, "active.json"))
}
func (s Store) Active() (Ticket, error) {
	var t Ticket
	b, err := s.read("active.json")
	if err != nil || json.Unmarshal(b, &t) != nil || !t.valid() {
		return Ticket{}, ErrProof
	}
	p, err := s.Verify(t.RestoreID, t.Epoch, t.Watermark)
	if err != nil || p != t {
		return Ticket{}, ErrProof
	}
	return t, nil
}
func (s Store) CheckBoot() error {
	if _, err := s.read("rebuild.json"); !errors.Is(err, os.ErrNotExist) {
		if _, e := s.RebuildTicket(); e != nil {
			return e
		}
		if _, e := s.read("active.json"); !errors.Is(e, os.ErrNotExist) {
			return ErrProof
		}
	}
	if _, err := s.read("applying.json"); !errors.Is(err, os.ErrNotExist) {
		return ErrProof
	}
	if _, err := s.read("active.json"); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	_, err := s.Active()
	return err
}
func (s Store) Finish(t Ticket) error {
	// 重启必须能识别中途失败，因此先归档一次性输入，最后移走 active。
	for _, name := range []string{"challenge.json", "transfer.json", "active.json"} {
		if err := os.Rename(filepath.Join(s.Dir, name), filepath.Join(s.Dir, t.Nonce+"-"+name)); err != nil {
			return err
		}
	}
	return nil
}

// CheckEpoch 即使恢复整份旧 SQLite，库外已经消费的时代也不允许倒退。
func (s Store) CheckEpoch(epoch int64) error {
	if err := s.ensure(); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "used-") {
			continue
		}
		b, err := s.read(entry.Name())
		if err != nil {
			return err
		}
		n, err := strconv.ParseInt(string(b), 10, 64)
		if err != nil || n < 1 || n > epoch {
			return ErrProof
		}
	}
	return nil
}

// CheckBinding 保证中断的离线重建不会被误认为一个全新未初始化实例。
func (s Store) CheckBinding(id *string, state string) error {
	if _, err := s.read("rebuild.json"); !errors.Is(err, os.ErrNotExist) {
		t, e := s.RebuildTicket()
		if e != nil || state != "ready_for_review" || id == nil || *id != t.RestoreID {
			return ErrProof
		}
	}
	if _, err := s.read("active.json"); !errors.Is(err, os.ErrNotExist) {
		t, e := s.Active()
		if e != nil || state == "normal" || id == nil || *id != t.RestoreID {
			return ErrProof
		}
	}
	return nil
}
