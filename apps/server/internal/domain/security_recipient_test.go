package domain

import (
	"context"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func TestSecurityNotificationRecipientIdentity(t *testing.T) {
	ctx := t.Context()
	db := mutationTestDB(t)
	users := repository.NewUserRepo(db)
	factors := repository.NewSecurityAuthFactorRepo(db)
	svc := NewSecurityIncidentService(factors, users)
	for _, name := range []string{"alice", "anna"} {
		if _, err := users.Create(name, "hash", "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE user SET email=? WHERE username=?", name+"@example.com", name); err != nil {
			t.Fatal(err)
		}
	}
	var uid int64
	if err := db.Get(&uid, "SELECT id FROM user WHERE username='alice'"); err != nil {
		t.Fatal(err)
	}
	if err := factors.Write(ctx, func(tx *sqlx.Tx) error {
		if err := repository.SetQQBindingTx(ctx, tx, uid, "mock-original", 1); err != nil {
			return err
		}
		_, err := EmitSecurityNotificationTx(ctx, tx, "security.test", "测试通知", "{}", time.Now())
		if err != nil {
			return err
		}
		return repository.SetQQBindingTx(ctx, tx, uid, "mock-new", 1)
	}); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	mailer := func(_ context.Context, to, _, _ string) error { got[to]++; return nil }
	qq := func(_ context.Context, to, _, _ string) error { got["qq"]++; return nil }
	if _, err := svc.DispatchPendingNotifications(ctx, mailer, qq); err != nil {
		t.Fatal(err)
	}
	if got["alice@example.com"] != 1 || got["anna@example.com"] != 1 || got["qq"] != 0 {
		t.Fatalf("同掩码邮箱应各送一次，改绑后旧通知不得转发：%v", got)
	}
}
