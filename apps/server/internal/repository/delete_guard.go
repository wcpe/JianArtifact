package repository

import (
	"errors"
	"slices"

	"github.com/jmoiron/sqlx"
)

var ErrRepositoryChanged = errors.New("仓库内容或授权已改变")

// DeleteEmpty 对空仓也使用事务，避免读取空列表到级联删除之间误删新上传。
func (r *RepoRepo) DeleteEmpty(repo *Repository, acl []Acl, aliases []string) error {
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = r.DeleteEmptyTx(tx, repo, acl, aliases); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteEmptyTx 在计划内资产删除之后、仓库行删除之前执行。仍有任何资产就整批回滚。
func (r *RepoRepo) DeleteEmptyTx(tx *sqlx.Tx, repo *Repository, acl []Acl, aliases []string) error {
	actual, err := listACL(tx, repo.ID)
	if err != nil {
		return err
	}
	var names []string
	if err := tx.Select(&names, "SELECT alias FROM repository_alias WHERE repository_id=? ORDER BY alias", repo.ID); err != nil {
		return err
	}
	if !slices.Equal(actual, acl) || !slices.Equal(names, aliases) {
		return ErrRepositoryChanged
	}
	result, err := tx.Exec(`DELETE FROM repository WHERE id=? AND name=? AND format=? AND type=? AND visibility=? AND config=? AND online=?
 AND NOT EXISTS(SELECT 1 FROM asset WHERE repository_id=?)`, repo.ID, repo.Name, repo.Format, repo.Type, repo.Visibility, repo.Config, repo.Online, repo.ID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrRepositoryChanged
	}
	return nil
}
