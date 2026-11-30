package notify

import (
	"context"
	"errors"
	"testing"
)

type taskDecision struct {
	visible bool
	err     error
}

func (d taskDecision) TaskNotificationVisibility(context.Context, uint64, uint64, uint64) (bool, error) {
	return d.visible, d.err
}
func TestRetiredTaskQueueSuppressedAcrossEveryPhase(t *testing.T) {
	for _, phase := range []string{"pending", "reddot", "backup", "read", "backup_message"} {
		t.Run(phase, func(t *testing.T) {
			job := NotifyJob{JobID: 5, FamilyID: 100, TargetUserID: 20, Level: LevelStrong, Payload: map[string]any{"type": "checkin_reminder", "task_id": uint64(7)}}
			if phase == "backup_message" {
				job.Payload["type"] = "backup_notification"
				job.Payload["source_type"] = "checkin_reminder"
			}
			store := &fakeNotifyStore{reddots: []NotifyJob{job}}
			channel := &fakeChannel{}
			svc := &Service{store: store, id: fakeIdentity{active: map[uint64]map[uint64]bool{100: {20: true}}}, channel: channel, tasks: taskDecision{}}
			var err error
			switch phase {
			case "pending", "backup_message":
				err = svc.processPending(context.Background(), &job, testNow)
			case "reddot":
				err = svc.escalateReddot(context.Background(), &job, testNow)
			case "backup":
				err = svc.escalateBackup(context.Background(), &job, testNow)
			case "read":
				rows, e := svc.ListReddotJobs(context.Background(), 20, 100)
				err = e
				if len(rows) != 0 {
					t.Fatal(rows)
				}
			}
			if err != nil || len(channel.sent) > 0 || len(store.created) > 0 {
				t.Fatal(err, channel.sent, store.created)
			}
			if phase != "read" && store.updatedStatus != StatusDone {
				t.Fatal("queue not suppressed", store.updatedStatus)
			}
		})
	}
}
func TestTaskLookupFailureKeepsQueueRetryable(t *testing.T) {
	for _, failure := range []error{errors.New("db down"), context.DeadlineExceeded, context.Canceled} {
		for _, phase := range []string{"pending", "reddot", "backup", "read"} {
			t.Run(phase+failure.Error(), func(t *testing.T) {
				job := NotifyJob{JobID: 5, FamilyID: 100, TargetUserID: 20, Level: LevelStrong, Payload: map[string]any{"type": "checkin_reminder", "task_id": uint64(7)}}
				store := &fakeNotifyStore{reddots: []NotifyJob{job}}
				channel := &fakeChannel{}
				svc := &Service{store: store, id: fakeIdentity{active: map[uint64]map[uint64]bool{100: {20: true}}}, channel: channel, tasks: taskDecision{err: failure}}
				var err error
				switch phase {
				case "pending":
					err = svc.processPending(context.Background(), &job, testNow)
				case "reddot":
					err = svc.escalateReddot(context.Background(), &job, testNow)
				case "backup":
					err = svc.escalateBackup(context.Background(), &job, testNow)
				case "read":
					_, err = svc.ListReddotJobs(context.Background(), 20, 100)
				}
				if err != failure || store.updateCount > 0 || len(channel.sent) > 0 {
					t.Fatal("lookup failure became terminal", err, store)
				}
			})
		}
	}
}
func TestTaskSourceMissingFailsClosed(t *testing.T) {
	svc := &Service{tasks: taskDecision{visible: true}}
	visible, err := svc.scheduleJobVisibility(context.Background(), &NotifyJob{Payload: map[string]any{"type": "checkin_reminder"}})
	if visible || err != nil {
		t.Fatal(visible, err)
	}
}
