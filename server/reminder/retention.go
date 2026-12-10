package reminder

import (
	"time"

	"smallgo/server/logger"

	"gorm.io/gorm"
)

// 投递记录只用于排障和「最近投递」展示，不需要永久保留。保留窗口按状态区分：
// 已结束的任务 30 天，已读通知 90 天，未读通知最多 365 天；未结束的任务
// （pending/retry/processing）不清理。
const (
	deliveryJobRetention        = 30 * 24 * time.Hour
	readNotificationRetention   = 90 * 24 * time.Hour
	unreadNotificationRetention = 365 * 24 * time.Hour
	retentionBatchSize          = 500
)

// pruneDeliveryHistory 分批清理过期投递记录与通知，返回删除的任务、尝试和通知数。
// 分批是为了避免一次性大事务长时间锁住 SQLite。
func pruneDeliveryHistory(db *gorm.DB, now time.Time) (jobs, attempts, notifications int64, err error) {
	jobCutoff := now.Add(-deliveryJobRetention)
	for {
		var ids []uint
		if err = db.Model(&DeliveryJob{}).
			Where("status IN ?", []string{"succeeded", "failed", "cancelled"}).
			Where("updated_at < ?", jobCutoff).
			Limit(retentionBatchSize).Pluck("id", &ids).Error; err != nil {
			return
		}
		if len(ids) == 0 {
			break
		}
		var removedAttempts, removedJobs int64
		err = db.Transaction(func(tx *gorm.DB) error {
			res := tx.Where("job_id IN ?", ids).Delete(&DeliveryAttempt{})
			if res.Error != nil {
				return res.Error
			}
			removedAttempts = res.RowsAffected
			res = tx.Where("id IN ?", ids).Delete(&DeliveryJob{})
			if res.Error != nil {
				return res.Error
			}
			removedJobs = res.RowsAffected
			return nil
		})
		if err != nil {
			return
		}
		jobs += removedJobs
		attempts += removedAttempts
		if removedJobs == 0 {
			break
		}
	}

	readCutoff := now.Add(-readNotificationRetention)
	unreadCutoff := now.Add(-unreadNotificationRetention)
	for {
		var ids []uint
		if err = db.Model(&Notification{}).
			Where("(read_at IS NOT NULL AND created_at < ?) OR created_at < ?", readCutoff, unreadCutoff).
			Limit(retentionBatchSize).Pluck("id", &ids).Error; err != nil {
			return
		}
		if len(ids) == 0 {
			break
		}
		res := db.Where("id IN ?", ids).Delete(&Notification{})
		if res.Error != nil {
			err = res.Error
			return
		}
		notifications += res.RowsAffected
		if res.RowsAffected == 0 {
			break
		}
	}
	if jobs > 0 || attempts > 0 || notifications > 0 {
		logger.Info("reminder: pruned %d delivery jobs, %d attempts, %d notifications", jobs, attempts, notifications)
	}
	return
}
