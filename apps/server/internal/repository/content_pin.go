package repository

import (
	"database/sql"
	"errors"
	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"time"
)

var ErrUntrustedDigest = errors.New("摘要尚未核准或与固定值不符")

type Pins struct{ db *persistence.DB }

func NewPins(db *persistence.DB) *Pins { return &Pins{db} }

type Pin struct {
	RepositoryID int64  `db:"repository_id" json:"repositoryId"`
	Path         string `db:"path" json:"path"`
	Digest       string `db:"digest" json:"sha256"`
	Size         int64  `db:"size" json:"size"`
	Approved     bool   `db:"approved" json:"approved"`
	Observed     int64  `db:"observed" json:"observed"`
}

func (p *Pins) Pending() ([]Pin, error) {
	out := []Pin{}
	err := p.db.Select(&out, "SELECT repository_id,path,digest,size,approved,observed FROM pending_pin ORDER BY observed,repository_id,path")
	return out, err
}
func (p *Pins) Approve(id int64, path, hash string) error {
	r, err := p.db.Exec("UPDATE pending_pin SET approved=1 WHERE repository_id=? AND path=? AND digest=?", id, path, hash)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrUntrustedDigest
	}
	return nil
}
func (p *Pins) Check(a *Asset) error {
	var n int
	err := p.db.Get(&n, "SELECT count(*) FROM content_pin WHERE repository_id=? AND path=? AND digest=? AND size=?", a.RepositoryID, a.Path, a.BlobHash, a.Size)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrUntrustedDigest
	}
	return nil
}

func decision(q sqlx.Queryer, a *Asset, proxy bool) (bool, error) {
	var pin Pin
	err := sqlx.Get(q, &pin, "SELECT digest,size FROM content_pin WHERE repository_id=? AND path=?", a.RepositoryID, a.Path)
	if errors.Is(err, sql.ErrNoRows) {
		if !proxy {
			return true, nil
		}
	} else if err != nil {
		return false, err
	} else if pin.Digest == a.BlobHash && pin.Size == a.Size {
		return true, nil
	}
	var approved int
	err = sqlx.Get(q, &approved, "SELECT count(*) FROM pending_pin WHERE repository_id=? AND path=? AND digest=? AND size=? AND approved=1", a.RepositoryID, a.Path, a.BlobHash, a.Size)
	return approved == 1, err
}

// Prepare 在写入事务前单独保留待核准摘要，不写入资产引用或原始字节。
func (p *Pins) Prepare(a *Asset, proxy bool) error {
	ok, e := decision(p.db, a, proxy)
	if e != nil || ok {
		return e
	}
	_, e = p.db.Exec(`INSERT INTO pending_pin(repository_id,path,digest,size,observed) VALUES(?,?,?,?,?)
 ON CONFLICT(repository_id,path) DO UPDATE SET digest=excluded.digest,size=excluded.size,approved=0,observed=excluded.observed
 WHERE pending_pin.digest<>excluded.digest OR pending_pin.size<>excluded.size`, a.RepositoryID, a.Path, a.BlobHash, a.Size, time.Now().Unix())
	if e != nil {
		return e
	}
	return ErrUntrustedDigest
}
func (p *Pins) Commit(tx *sqlx.Tx, a *Asset, proxy bool) error {
	ok, e := decision(tx, a, proxy)
	if e != nil {
		return e
	}
	if !ok {
		return ErrUntrustedDigest
	}
	_, e = tx.Exec(`INSERT INTO content_pin(repository_id,path,digest,size) VALUES(?,?,?,?)
 ON CONFLICT(repository_id,path) DO UPDATE SET digest=excluded.digest,size=excluded.size`, a.RepositoryID, a.Path, a.BlobHash, a.Size)
	if e != nil {
		return e
	}
	_, e = tx.Exec("DELETE FROM pending_pin WHERE repository_id=? AND path=? AND digest=?", a.RepositoryID, a.Path, a.BlobHash)
	return e
}

// Enroll 仅允许离线为已存在的内容首次建档，禁止借此重写旧钉。
func (p *Pins) Enroll(a *Asset) error {
	r, e := p.db.Exec(`INSERT INTO content_pin(repository_id,path,digest,size)
 SELECT repository_id,path,blob_hash,size FROM asset WHERE repository_id=? AND path=? AND blob_hash=? AND size=? ON CONFLICT DO NOTHING`, a.RepositoryID, a.Path, a.BlobHash, a.Size)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n == 0 {
		return p.Check(a)
	}
	return nil
}
