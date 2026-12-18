package repository

import (
	"database/sql"
	"errors"

	"github.com/jmoiron/sqlx"

	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
)

// UserGroupRepo 读写 user_group 与 user_group_member 两张表（迁移 0046）。
//
// 组是授权主体之一：组本身只承载「名字 + 描述」，授权关系由 acl 表指向组 ID，
// 成员关系由 user_group_member 表承载。因此删组需要连带清理 acl 条目（由
// AclRepo.DeleteByGroup 承担，本仓储不感知 acl），成员与组名唯一性由表约束兜底。
type UserGroupRepo struct{ db *persistence.DB }

// NewUserGroupRepo 构造 UserGroupRepo。
func NewUserGroupRepo(db *persistence.DB) *UserGroupRepo { return &UserGroupRepo{db: db} }

// Create 新建用户组，返回新 ID。组名重复由 UNIQUE 约束拒绝（调用方负责转成友好错误）。
func (r *UserGroupRepo) Create(name, description string) (int64, error) {
	res, err := r.db.Exec(
		`INSERT INTO user_group (name, description) VALUES (?, ?)`,
		name, description,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// List 返回全部分组（按 name 升序，便于管理面稳定展示）。
func (r *UserGroupRepo) List() ([]UserGroup, error) {
	var groups []UserGroup
	err := r.db.Select(&groups,
		`SELECT id, name, description, created_at FROM user_group ORDER BY name`)
	return groups, err
}

// GetByID 按 ID 取组；不存在返回 ErrNotFound。
func (r *UserGroupRepo) GetByID(id int64) (*UserGroup, error) {
	var g UserGroup
	err := r.db.Get(&g, `SELECT id, name, description, created_at FROM user_group WHERE id = ?`, id)
	return &g, mapNoRows(err)
}

// GetByName 按组名取组；不存在返回 ErrNotFound。
func (r *UserGroupRepo) GetByName(name string) (*UserGroup, error) {
	var g UserGroup
	err := r.db.Get(&g, `SELECT id, name, description, created_at FROM user_group WHERE name = ?`, name)
	return &g, mapNoRows(err)
}

// Update 更新组名与描述（空串表示不改）。不存在返回 ErrNotFound。
func (r *UserGroupRepo) Update(id int64, name, description string) error {
	res, err := r.db.Exec(
		`UPDATE user_group SET
			name = COALESCE(NULLIF(?, ''), name),
			description = COALESCE(NULLIF(?, ''), description)
		WHERE id = ?`,
		name, description, id,
	)
	return affected(res, err)
}

// Delete 删除用户组。成员关系由外键 CASCADE 清理；ACL 条目由调用方显式清理。
func (r *UserGroupRepo) Delete(id int64) error {
	res, err := r.db.Exec(`DELETE FROM user_group WHERE id = ?`, id)
	return affected(res, err)
}

// AddMember 把用户加入组；已存在或组/用户不存在时返回错误（由约束或外键拒绝）。
func (r *UserGroupRepo) AddMember(groupID, userID int64) error {
	_, err := r.db.Exec(
		`INSERT OR IGNORE INTO user_group_member (group_id, user_id) VALUES (?, ?)`,
		groupID, userID,
	)
	return err
}

// RemoveMember 把用户移出组；关系不存在返回 ErrNotFound。
func (r *UserGroupRepo) RemoveMember(groupID, userID int64) error {
	res, err := r.db.Exec(
		`DELETE FROM user_group_member WHERE group_id = ? AND user_id = ?`,
		groupID, userID,
	)
	return affected(res, err)
}

// MemberRow 是「组成员」的展示行：用户 ID / 用户名 + 加入该组的时间。
//
// 单独定义一个行模型而不是复用 User，是因为「加入时间」属于关联表而非用户表，
// 而管理面的成员列表正要展示它；把两个来源的列拼成一条记录，比让调用方先查成员
// 再逐个回查用户更省一次往返，也避免调用方自己拼 SQL。
type MemberRow struct {
	UserID    int64  `db:"user_id"`
	Username  string `db:"username"`
	CreatedAt string `db:"created_at"`
}

// ListMembers 列出组的全部成员用户（按用户名升序）。
func (r *UserGroupRepo) ListMembers(groupID int64) ([]User, error) {
	var us []User
	err := r.db.Select(&us,
		`SELECT u.id, u.username, u.password_hash, u.role, u.status, u.web_login_disabled, u.created_at,
			u.email, u.auth_source, u.external_subject
		FROM user_group_member m JOIN user u ON u.id = m.user_id
		WHERE m.group_id = ? ORDER BY u.username`, groupID)
	return us, err
}

// ListMemberRows 列出组成员（按用户名升序），带加入时间。
// 供管理面成员列表使用：与 ListMembers 同源同序，只是多取关联表的 created_at。
func (r *UserGroupRepo) ListMemberRows(groupID int64) ([]MemberRow, error) {
	var rows []MemberRow
	err := r.db.Select(&rows,
		`SELECT m.user_id, u.username, m.created_at
		FROM user_group_member m JOIN user u ON u.id = m.user_id
		WHERE m.group_id = ? ORDER BY u.username`, groupID)
	return rows, err
}

// MemberJoinedAt 取某用户加入某组的时间；不存在返回 ErrNotFound。
// 供「加入成员」端点回填 createdAt（无需为一条记录拉全量列表）。
func (r *UserGroupRepo) MemberJoinedAt(groupID, userID int64) (string, error) {
	var at string
	err := r.db.Get(&at,
		`SELECT created_at FROM user_group_member WHERE group_id = ? AND user_id = ?`, groupID, userID)
	if err != nil {
		return "", mapNoRows(err)
	}
	return at, nil
}

// ListGroupsOfUser 列出某用户所属的全部组 ID（升序）。
//
// 这是鉴权热路径：一次授权判定要先展开该用户的全部组，故只取 ID（不 JOIN，
// 不多取列），交给 Subject.GroupIDs 下推到 SQL 的 IN 子句。
func (r *UserGroupRepo) ListGroupsOfUser(userID int64) ([]int64, error) {
	var ids []int64
	err := r.db.Select(&ids,
		`SELECT group_id FROM user_group_member WHERE user_id = ? ORDER BY group_id`, userID)
	return ids, err
}

// ListGroupsOfUserTx 与 ListGroupsOfUser 同口径，在调用方事务内展开组归属。
// 完成事务内的授权复核必须读本次提交同一快照，且不得在持写锁期间另从连接池借连接——
// 并发下会与等写锁的事务互相占满连接池而自锁死。
func (r *UserGroupRepo) ListGroupsOfUserTx(tx *sqlx.Tx, userID int64) ([]int64, error) {
	var ids []int64
	err := tx.Select(&ids,
		`SELECT group_id FROM user_group_member WHERE user_id = ? ORDER BY group_id`, userID)
	return ids, err
}

// mapNoRows 把 sql.ErrNoRows 归一为本包约定的 ErrNotFound。
func mapNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
