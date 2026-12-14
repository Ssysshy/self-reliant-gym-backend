-- 拍照识器材的个人历史：每人只保留最近 5 条，写入时顺手清理更早的。
-- payload 存识别结果的完整 JSON，改名只改 name 列，正文不用重写。
CREATE TABLE IF NOT EXISTS gear_histories (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  user_id BIGINT UNSIGNED NOT NULL,
  name VARCHAR(64) NOT NULL DEFAULT '',
  payload JSON NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  KEY idx_gear_history_user (user_id, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
