package reminder

import (
	"testing"
	"time"
)

func TestPruneDeliveryHistoryKeepsActiveAndRecentRows(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()

	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	old := now.Add(-40 * 24 * time.Hour)
	mkJob := func(id uint, status string, reminderID uint, updated time.Time) DeliveryJob {
		job := DeliveryJob{
			UserID: 701, ReminderID: reminderID, Channel: ChannelInApp,
			ScheduledFor: updated, RunAt: updated, Status: status,
			IdempotencyKey: "retention-" + status + "-" + updated.Format("20060102"),
		}
		if err := appDB.Create(&job).Error; err != nil {
			t.Fatalf("create job: %v", err)
		}
		if err := appDB.Model(&DeliveryJob{}).Where("id = ?", job.ID).UpdateColumn("updated_at", updated).Error; err != nil {
			t.Fatalf("age job: %v", err)
		}
		return job
	}
	oldJob := mkJob(1, "succeeded", 801, old)
	recentJob := mkJob(2, "succeeded", 802, now.Add(-time.Hour))
	pendingJob := mkJob(3, "pending", 803, old)

	if err := appDB.Create(&DeliveryAttempt{JobID: oldJob.ID, AttemptNo: 1, StartedAt: old, FinishedAt: old, Result: "success"}).Error; err != nil {
		t.Fatal(err)
	}
	oldReadAt := now.Add(-100 * 24 * time.Hour)
	oldRead := Notification{UserID: 701, Type: "reminder", Title: "old read", ReadAt: &oldReadAt, CreatedAt: oldReadAt}
	oldUnread := Notification{UserID: 701, Type: "reminder", Title: "old unread", CreatedAt: now.Add(-366 * 24 * time.Hour)}
	recentNotification := Notification{UserID: 701, Type: "reminder", Title: "recent", CreatedAt: now.Add(-time.Hour)}
	for _, n := range []*Notification{&oldRead, &oldUnread, &recentNotification} {
		if err := appDB.Create(n).Error; err != nil {
			t.Fatal(err)
		}
	}

	jobs, attempts, notifications, err := pruneDeliveryHistory(appDB, now)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if jobs != 1 || attempts != 1 || notifications != 2 {
		t.Fatalf("pruned = (%d,%d,%d), want (1,1,2)", jobs, attempts, notifications)
	}

	var jobCount int64
	if err := appDB.Model(&DeliveryJob{}).Where("id = ?", oldJob.ID).Count(&jobCount).Error; err != nil || jobCount != 0 {
		t.Fatalf("old job still present: count=%d err=%v", jobCount, err)
	}
	if err := appDB.Model(&DeliveryJob{}).Where("id IN ?", []uint{recentJob.ID, pendingJob.ID}).Count(&jobCount).Error; err != nil || jobCount != 2 {
		t.Fatalf("active/recent jobs removed: count=%d err=%v", jobCount, err)
	}
	if err := appDB.Model(&DeliveryAttempt{}).Where("job_id = ?", oldJob.ID).Count(&jobCount).Error; err != nil || jobCount != 0 {
		t.Fatalf("old attempt still present: count=%d err=%v", jobCount, err)
	}
	if err := appDB.Model(&Notification{}).Where("id IN ?", []uint{oldRead.ID, oldUnread.ID}).Count(&jobCount).Error; err != nil || jobCount != 0 {
		t.Fatalf("old notifications still present: count=%d err=%v", jobCount, err)
	}
	if err := appDB.Model(&Notification{}).Where("id = ?", recentNotification.ID).Count(&jobCount).Error; err != nil || jobCount != 1 {
		t.Fatalf("recent notification removed: count=%d err=%v", jobCount, err)
	}
}
