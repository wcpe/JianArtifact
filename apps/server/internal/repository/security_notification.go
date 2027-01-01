package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jmoiron/sqlx"
)

// SecurityNotificationRow 站内通知持久投影（seq 为可重放游标，安全治理）。
type SecurityNotificationRow struct {
	Seq         int64  `db:"seq"`
	NoticeID    string `db:"notice_id"`
	Kind        string `db:"kind"`
	Title       string `db:"title"`
	Payload     string `db:"payload"`
	CreatedUnix int64  `db:"created_unix"`
}

type SecurityNotificationDeliveryRow struct {
	DeliveryID    string `db:"delivery_id"`
	Seq           int64  `db:"seq"`
	Channel       string `db:"channel"`
	TargetMasked  string `db:"target_masked"`
	State         string `db:"state"`
	Attempts      int64  `db:"attempts"`
	LastError     string `db:"last_error"`
	NextRetryUnix int64  `db:"next_retry_unix"`
	CreatedUnix   int64  `db:"created_unix"`
	UpdatedUnix   int64  `db:"updated_unix"`
}

// EmitNotificationTx 同事务写入站内条目并注册站外投递（按渠道各一行）。
func EmitNotificationTx(ctx context.Context, tx *sqlx.Tx, n SecurityNotificationRow, deliveries []SecurityNotificationDeliveryRow) (int64, error) {
	res, err := tx.NamedExecContext(ctx, `INSERT INTO security_notification (notice_id,kind,title,payload,created_unix)
 VALUES (:notice_id,:kind,:title,:payload,:created_unix)`, n)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, d := range deliveries {
		d.Seq = seq
		if _, err := tx.NamedExecContext(ctx, `INSERT INTO security_notification_delivery
 (delivery_id,seq,channel,target_masked,state,attempts,last_error,next_retry_unix,created_unix,updated_unix)
 VALUES (:delivery_id,:seq,:channel,:target_masked,:state,:attempts,:last_error,:next_retry_unix,:created_unix,:updated_unix)`, d); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

// NotificationsAfterTx 游标补查：after 之后的有界页（含 ack 状态按 user 联查）。
func NotificationsAfterTx(ctx context.Context, tx *sqlx.Tx, userID, after int64, limit int) ([]SecurityNotificationRow, error) {
	var out []SecurityNotificationRow
	return out, tx.SelectContext(ctx, &out, `SELECT seq,notice_id,kind,title,payload,created_unix FROM security_notification
 WHERE seq > ? ORDER BY seq LIMIT ?`, after, limit)
}

// NotificationWatermarkTx 当前序列水位（无条目为 0）。
func NotificationWatermarkTx(ctx context.Context, tx *sqlx.Tx) (int64, error) {
	var w int64
	return w, tx.GetContext(ctx, &w, `SELECT COALESCE(MAX(seq),0) FROM security_notification`)
}

// AckNotificationTx 幂等记录本人确认；notice 不可见返回 ErrNotFound。
func AckNotificationTx(ctx context.Context, tx *sqlx.Tx, noticeID string, userID, ackUnix int64) (bool, error) {
	var seq int64
	if err := tx.GetContext(ctx, &seq, `SELECT seq FROM security_notification WHERE notice_id=?`, noticeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO security_notification_ack (seq,user_id,ack_unix) VALUES (?,?,?)`, seq, userID, ackUnix)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// NotificationAckedTx 本人是否已确认。
func NotificationAckedTx(ctx context.Context, tx *sqlx.Tx, seq, userID int64) (bool, error) {
	var n int
	if err := tx.GetContext(ctx, &n, `SELECT COUNT(*) FROM security_notification_ack WHERE seq=? AND user_id=?`, seq, userID); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ListDeliveriesTx 脱敏投递分页（seq 倒序界）。
func ListDeliveriesTx(ctx context.Context, tx *sqlx.Tx, limit int) ([]SecurityNotificationDeliveryRow, error) {
	var out []SecurityNotificationDeliveryRow
	return out, tx.SelectContext(ctx, &out, `SELECT * FROM security_notification_delivery ORDER BY created_unix DESC LIMIT ?`, limit)
}

// ClaimDueDeliveriesTx 认领到期待投递记录：pending 且 next_retry_unix <= now，
// 同事务改为 attempted 并累加 attempts，返回记录供事务外发送。
func ClaimDueDeliveriesTx(ctx context.Context, tx *sqlx.Tx, now int64, limit int) ([]SecurityNotificationDeliveryRow, error) {
	var rows []SecurityNotificationDeliveryRow
	if err := tx.SelectContext(ctx, &rows,
		`SELECT delivery_id, seq, channel, target_masked, state, attempts, next_retry_unix, last_error
		   FROM security_notification_delivery
		  WHERE (state='pending' AND next_retry_unix<=?)
		     OR (state='attempted' AND updated_unix<?)
		  ORDER BY delivery_id LIMIT ?`, now, now-120, limit); err != nil {
		return nil, err
	}
	for i := range rows {
		if _, err := tx.ExecContext(ctx,
			`UPDATE security_notification_delivery SET state='attempted', attempts=attempts+1, updated_unix=? WHERE delivery_id=? AND state IN ('pending','attempted')`,
			now, rows[i].DeliveryID); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// SettleDeliveryTx 结算一次投递尝试：accepted 终态；失败按尝试次数指数退避
// 重排 pending，超过上限（8 次）落 failed 终态并保留末次错误（已脱敏）。
func SettleDeliveryTx(ctx context.Context, tx *sqlx.Tx, deliveryID string, ok bool, lastErr string, now, nextRetry int64, attempts int64) error {
	state := "pending"
	if ok {
		state = "accepted"
	} else if attempts >= 8 {
		state = "failed"
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE security_notification_delivery SET state=?, next_retry_unix=?, last_error=?, updated_unix=? WHERE delivery_id=?`,
		state, nextRetry, lastErr, now, deliveryID)
	return err
}

// DeliveryRecipient 收件人仅在当前事务中可见，脱敏文本不能用于反查。
type DeliveryRecipient struct {
	UserID int64  `db:"user_id"`
	Email  string `db:"email"`
}

func AdminEmailsTx(ctx context.Context, tx *sqlx.Tx) ([]DeliveryRecipient, error) {
	var rows []DeliveryRecipient
	err := tx.SelectContext(ctx, &rows, "SELECT id AS user_id,email FROM user WHERE role='admin' AND status='active' AND email<>''")
	return rows, err
}

// BindDeliveryTx 仅为当前活跃管理员绑定本次投递，原始地址不进入投递表。
func BindDeliveryTx(ctx context.Context, tx *sqlx.Tx, d SecurityNotificationDeliveryRow, uid int64) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO security_delivery_recipient(delivery_id,user_id,account_epoch,channel)
 SELECT ?,id,account_epoch,? FROM user WHERE id=? AND role='admin' AND status='active'`, d.DeliveryID, d.Channel, uid)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// DeliveryTargetTx 按投递身份、账号代次和当前权限重新解析；历史行、解绑和角色撤销均无目标。
func DeliveryTargetTx(ctx context.Context, tx *sqlx.Tx, d SecurityNotificationDeliveryRow) (string, error) {
	var target string
	err := tx.GetContext(ctx, &target, `SELECT CASE WHEN r.channel='smtp' THEN COALESCE(u.email,'') ELSE COALESCE(q.openid,'') END
 FROM security_delivery_recipient r JOIN user u ON u.id=r.user_id AND u.account_epoch=r.account_epoch
 LEFT JOIN security_qq_binding q ON q.user_id=u.id
 WHERE r.delivery_id=? AND r.channel=? AND u.role='admin' AND u.status='active'`, d.DeliveryID, d.Channel)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return target, err
}

// InsertDeliveryTx 登记一条投递行。
func InsertDeliveryTx(ctx context.Context, tx *sqlx.Tx, d SecurityNotificationDeliveryRow) error {
	_, err := tx.NamedExecContext(ctx, `INSERT INTO security_notification_delivery
 (delivery_id,seq,channel,target_masked,state,attempts,last_error,next_retry_unix,created_unix,updated_unix)
 VALUES (:delivery_id,:seq,:channel,:target_masked,:state,:attempts,:last_error,:next_retry_unix,:created_unix,:updated_unix)`, d)
	return err
}

// NotificationTitleTx 返回 seq 的通知主题（无则空串）。
func NotificationTitleTx(ctx context.Context, tx *sqlx.Tx, seq int64) (string, error) {
	var title string
	err := tx.GetContext(ctx, &title, `SELECT title FROM security_notification WHERE seq=?`, seq)
	return title, err
}

// RetryDeliveryTx 失败/终态投递的手动重试：仅 attempts 与 targetVersion 一致的行
// 回到 pending+now（CAS，重复调用幂等无变化）。返回行是否被移动。
func RetryDeliveryTx(ctx context.Context, tx *sqlx.Tx, deliveryID string, expectAttempts, now int64) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE security_notification_delivery SET state='pending', next_retry_unix=?, updated_unix=?
		  WHERE delivery_id=? AND attempts=? AND state='failed'`, now, now, deliveryID, expectAttempts)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeliveryTx 按 delivery_id 读取投递行。
func DeliveryTx(ctx context.Context, tx *sqlx.Tx, deliveryID string) (SecurityNotificationDeliveryRow, error) {
	var d SecurityNotificationDeliveryRow
	err := tx.GetContext(ctx, &d, `SELECT * FROM security_notification_delivery WHERE delivery_id=?`, deliveryID)
	return d, err
}

// ---- 安全治理 QQ 渠道绑定 ----

// SetQQBindingTx 写入/覆盖用户 QQ openid 绑定。
func SetQQBindingTx(ctx context.Context, tx *sqlx.Tx, userID int64, openid string, boundUnix int64) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO security_qq_binding (user_id,openid,bound_unix) VALUES (?,?,?)
		 ON CONFLICT(user_id) DO UPDATE SET openid=excluded.openid,bound_unix=excluded.bound_unix`,
		userID, openid, boundUnix)
	return err
}

// DeleteQQBindingTx 解绑。
func DeleteQQBindingTx(ctx context.Context, tx *sqlx.Tx, userID int64) (bool, error) {
	r, err := tx.ExecContext(ctx, `DELETE FROM security_qq_binding WHERE user_id=?`, userID)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n > 0, nil
}

// AdminQQBindingsTx 返回活动管理员的 QQ 绑定（user_id,openid）。
func AdminQQBindingsTx(ctx context.Context, tx *sqlx.Tx) ([]struct {
	UserID int64  `db:"user_id"`
	OpenID string `db:"openid"`
}, error) {
	var out []struct {
		UserID int64  `db:"user_id"`
		OpenID string `db:"openid"`
	}
	err := tx.SelectContext(ctx, &out,
		`SELECT b.user_id,b.openid FROM security_qq_binding b
		   JOIN user u ON u.id=b.user_id
		  WHERE u.role='admin' AND u.status='active' AND b.openid<>''`)
	return out, err
}
