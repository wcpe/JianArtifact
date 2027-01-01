-- 脱敏目标只供展示。旧记录不能从掩码推断原收件人，保留历史但不补猜归属。
CREATE TABLE security_delivery_recipient (
    delivery_id TEXT PRIMARY KEY REFERENCES security_notification_delivery(delivery_id) ON DELETE CASCADE,
    user_id INTEGER NOT NULL REFERENCES user(id) ON DELETE CASCADE,
    account_epoch INTEGER NOT NULL,
    channel TEXT NOT NULL CHECK(channel IN ('smtp','qq'))
) STRICT;
CREATE INDEX idx_security_delivery_user ON security_delivery_recipient(user_id,channel);

-- 失效同步进入原业务事务。即使改回原值也不能重新消费旧授权。
CREATE TRIGGER security_delivery_user_changed AFTER UPDATE OF email,role,status,account_epoch ON user
WHEN OLD.role IS NOT NEW.role OR OLD.status IS NOT NEW.status OR OLD.account_epoch IS NOT NEW.account_epoch OR OLD.email IS NOT NEW.email
BEGIN
    DELETE FROM security_delivery_recipient WHERE user_id=OLD.id AND
      (channel='smtp' OR OLD.role IS NOT NEW.role OR OLD.status IS NOT NEW.status OR OLD.account_epoch IS NOT NEW.account_epoch);
END;

CREATE TRIGGER security_delivery_qq_changed AFTER UPDATE OF openid ON security_qq_binding
WHEN OLD.openid IS NOT NEW.openid
BEGIN
    DELETE FROM security_delivery_recipient WHERE user_id=OLD.user_id AND channel='qq';
END;

CREATE TRIGGER security_delivery_qq_deleted AFTER DELETE ON security_qq_binding
BEGIN
    DELETE FROM security_delivery_recipient WHERE user_id=OLD.user_id AND channel='qq';
END;
