-- 拍照识器材：次数配额 + 识别结果缓存。
-- 配额一行一个用户：trial_used 是非会员终身体验次数，day/day_used 是会员当天次数。
-- trial_bonus 先留 0，后续接激励广告时看一次加一次，不用改表结构。
-- 不存原图，只存 sha256 与结构化结果，避免隐私和存储成本。
CREATE TABLE IF NOT EXISTS gear_quotas (
  user_id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
  trial_used INT NOT NULL DEFAULT 0,
  trial_bonus INT NOT NULL DEFAULT 0,
  day DATE NOT NULL DEFAULT '1970-01-01',
  day_used INT NOT NULL DEFAULT 0,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS gear_recognitions (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  image_hash CHAR(64) NOT NULL,
  name VARCHAR(64) NOT NULL DEFAULT '',
  payload JSON NOT NULL,
  model VARCHAR(64) NOT NULL DEFAULT '',
  hits INT NOT NULL DEFAULT 1,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE KEY uk_gear_hash (image_hash),
  KEY idx_gear_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
