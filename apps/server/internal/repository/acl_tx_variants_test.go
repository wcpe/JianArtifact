package repository_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 事务变体与连接池版本必须判定一致：完成事务内的权限复核全部走 Tx，
// 两条路径一旦分叉，事务内就会放过（或误拒）事务外允许的授权。
func TestAclAndGroupTxVariantsMatchNonTx(t *testing.T) {
	db, err := persistence.Open(filepath.Join(t.TempDir(), "acl-tx.db"))
	if err != nil {
		t.Fatalf("打开数据库：%v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	groups := repository.NewUserGroupRepo(db)
	acls := repository.NewAclRepo(db)
	repos := repository.NewRepoRepo(db)
	users := repository.NewUserRepo(db)

	repoID, err := repos.Create("acl-tx-repo", "raw", "hosted", "private", "{}")
	if err != nil {
		t.Fatalf("创建仓库：%v", err)
	}
	alice, err := users.Create("alice", "hash-a", "user")
	if err != nil {
		t.Fatalf("建 alice：%v", err)
	}
	stranger, err := users.Create("stranger", "hash-s", "user")
	if err != nil {
		t.Fatalf("建 stranger：%v", err)
	}
	gid, err := groups.Create("team", "")
	if err != nil {
		t.Fatalf("建组：%v", err)
	}
	if err := groups.AddMember(gid, alice); err != nil {
		t.Fatalf("alice 加入组：%v", err)
	}
	// 组授予 write（经动作蕴含覆盖 publish），用户分支单独授予 stranger read。
	if err := acls.Replace(repoID, []repository.Acl{
		{SubjectType: repository.SubjectTypeGroup, SubjectGroupID: gid, Action: repository.ActionWrite},
		{SubjectType: repository.SubjectTypeUser, SubjectID: stranger, Action: repository.ActionRead},
	}); err != nil {
		t.Fatalf("写 ACL：%v", err)
	}

	ctx := context.Background()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatalf("开启事务：%v", err)
	}
	defer func() { _ = tx.Rollback() }()

	wantGroups, err := groups.ListGroupsOfUser(alice)
	if err != nil {
		t.Fatalf("非事务列组：%v", err)
	}
	gotGroups, err := groups.ListGroupsOfUserTx(tx, alice)
	if err != nil {
		t.Fatalf("事务内列组：%v", err)
	}
	if !slices.Equal(gotGroups, wantGroups) {
		t.Fatalf("事务内组归属=%v，非事务=%v", gotGroups, wantGroups)
	}

	subjects := map[string]repository.Subject{
		"组主体":    {UserID: alice, GroupIDs: wantGroups},
		"无组用户主体": repository.UserSubject(stranger),
	}
	for name, subject := range subjects {
		for _, action := range []string{repository.ActionRead, repository.ActionWrite, repository.ActionPublish} {
			want, err := acls.HasPermission(repoID, subject, action)
			if err != nil {
				t.Fatalf("%s 非事务判定 %s：%v", name, action, err)
			}
			got, err := acls.HasPermissionTx(tx, repoID, subject, action)
			if err != nil {
				t.Fatalf("%s 事务内判定 %s：%v", name, action, err)
			}
			if got != want {
				t.Fatalf("%s 动作 %s 判定分叉：事务内=%v 非事务=%v", name, action, got, want)
			}
		}
	}
}
