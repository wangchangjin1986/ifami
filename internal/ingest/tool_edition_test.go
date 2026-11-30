package ingest

import (
	"context"
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"testing"
	"time"
)

type countedImages struct {
	ImageStore
	deletes int
}

func (i *countedImages) DeleteJob(fid, jid uint64) error {
	i.deletes++
	return i.ImageStore.DeleteJob(fid, jid)
}
func TestTerminalEffectsRequireThisExecutionToSave(t *testing.T) {
	for _, outcome := range []string{"saved", "cas_lost", "db_error", "recovery_cas_lost"} {
		t.Run(outcome, func(t *testing.T) {
			svc, mock, images, notifier := newSvc(t, &fakeRecognizer{}, roleAdmin)
			tracked := &countedImages{ImageStore: images}
			svc.images = tracked
			if outcome == "recovery_cas_lost" {
				mock.ExpectBegin()
				mock.ExpectExec("UPDATE `ingest_jobs`").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
				mock.ExpectQuery("FROM `ingest_jobs`").WillReturnRows(sqlmock.NewRows([]string{"job_id", "family_id", "creator_user_id", "status", "images", "stats", "attempts"}).AddRow(5, 100, 1, StatusRunning, "[]", "{}", 1))
			}
			mock.ExpectBegin()
			update := mock.ExpectExec("UPDATE `ingest_jobs`")
			if outcome == "db_error" {
				update.WillReturnError(errors.New("db unavailable"))
				mock.ExpectRollback()
			} else {
				rows := int64(0)
				if outcome == "saved" {
					rows = 1
				}
				update.WillReturnResult(sqlmock.NewResult(0, rows))
				mock.ExpectCommit()
			}
			if outcome == "recovery_cas_lost" {
				cutoff := time.Now().Add(-time.Hour)
				svc.Run(context.Background(), 5, &cutoff)
			} else {
				svc.execute(context.Background(), &Job{JobID: 5, FamilyID: 100, CreatorUserID: 1, Status: StatusRunning}, svc.now())
			}
			if outcome == "saved" {
				if tracked.deletes != 1 || len(notifier.got) != 1 {
					t.Fatal("committed terminal effects missing", tracked.deletes, len(notifier.got))
				}
			} else if tracked.deletes != 0 || len(notifier.got) != 0 {
				t.Fatal("uncommitted local terminal result caused effects", tracked.deletes, len(notifier.got))
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
