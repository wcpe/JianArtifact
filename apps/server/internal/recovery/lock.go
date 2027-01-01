package recovery

import (
	"errors"
	"os"
	"path/filepath"
)

// Acquire 串行化服务生命周期与停机签发。源进入封存后不得再开服务。
func (s Store) Acquire() (*os.File, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, "owner.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lock(f); err != nil {
		_ = f.Close()
		return nil, errors.New("节点仍在运行，请先停止并排空服务")
	}
	if err = s.CheckSource(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
