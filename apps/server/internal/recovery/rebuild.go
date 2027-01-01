package recovery

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// NewRebuild 把本机离线认领与源端签名转移分开。凭据只能恢复一个不含旧对象的新库。
func (s Store) NewRebuild(packageID, digest string) (Ticket, error) {
	t := Ticket{RestoreID: "rebuild-" + randomID(), PackageID: packageID, DatabaseSHA256: digest,
		Target: randomID(), Nonce: randomID(), Deadline: time.Now().Add(24 * time.Hour).Unix()}
	raw, err := json.Marshal(t)
	if err != nil {
		return Ticket{}, err
	}
	return t, s.create("rebuild.json", raw)
}

func (s Store) RebuildTicket() (Ticket, error) {
	var t Ticket
	b, err := s.read("rebuild.json")
	if err != nil || json.Unmarshal(b, &t) != nil || !validID(t.Nonce) || !validID(t.Target) || !validID(t.DatabaseSHA256) || t.Source != "" || t.PackageID == "" || t.Epoch != 0 || t.Watermark != 0 || t.Deadline <= time.Now().Unix() || len(t.RestoreID) != 72 {
		return Ticket{}, ErrProof
	}
	if _, err = s.read("used-" + t.Nonce); !errors.Is(err, os.ErrNotExist) {
		return Ticket{}, ErrProof
	}
	return t, nil
}

// ConsumeRebuild 不共用签名校验通道。新库只能由本机认领记录推进一次。
func (s Store) ConsumeRebuild(id string) (Ticket, error) {
	t, err := s.RebuildTicket()
	if err != nil || t.RestoreID != id {
		return Ticket{}, ErrProof
	}
	if err = s.create("used-"+t.Nonce, []byte("1")); err != nil {
		return Ticket{}, err
	}
	return t, nil
}

func (s Store) FinishRebuild(t Ticket) error {
	return os.Rename(filepath.Join(s.Dir, "rebuild.json"), filepath.Join(s.Dir, t.Nonce+"-rebuild.json"))
}
