package task

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"ifami/internal/pkg/httpx"
	"math"
	"regexp"
	"strings"
	"testing"
)

type toolMembership struct {
	fakeTaskMembership
	err error
}

func (m toolMembership) RequireActive(ctx context.Context, uid, fid uint64) (uint64, string, error) {
	if m.err != nil {
		return 0, "", m.err
	}
	return 1, roleAdmin, nil
}
func TestPublicPhotoCapabilitiesRetiredWithoutStorage(t *testing.T) {
	svc := &Service{id: toolMembership{}}
	if out, err := svc.SubmitPhotoCheckin(context.Background(), 1, 100, 5, &PhotoInput{Data: []byte("private-image"), IdempotencyKey: "old-key"}); out != nil || err != ErrContentDisabled {
		t.Fatal(out, err)
	}
	if image, _, err := svc.CheckinPhoto(context.Background(), 1, 100, 5); len(image) > 0 || err != ErrContentDisabled {
		t.Fatal(err)
	}
	denied := &httpx.Err{Code: 1005, HTTP: 403, Message: "denied"}
	svc.id = toolMembership{err: denied}
	if _, err := svc.SubmitPhotoCheckin(context.Background(), 1, 200, 5, nil); err != denied {
		t.Fatal("membership boundary lost", err)
	}
}
func TestNumericPayloadRejectsContentAndInvalidNumbers(t *testing.T) {
	for _, payload := range []map[string]any{{"count": 1.0, "note": "UGC"}, {"count": 1.0, "image": "data:image"}, {"count": 1.0, "url": "https://private"}, {"seconds": math.Inf(1)}, {"seconds": math.NaN()}, {"count": 0.0}, {"count": "5"}, {"count": map[string]any{"text": "note"}}} {
		if err := validatePayload(GoalCount, payload, ""); err == nil {
			t.Fatal("accepted", payload)
		}
	}
	for _, payload := range []map[string]any{{"seconds": 60.0}, {"count": 5.0}, {"seconds": 60.0, "count": 5.0}} {
		if err := validatePayload(GoalTimer, payload, ""); err != nil {
			t.Fatal(err)
		}
	}
}
func TestHistoricalCheckinDTODoesNotExposeStoredContent(t *testing.T) {
	view := toCheckinView(&Checkin{CheckinID: 5, TaskID: 7, Payload: map[string]any{"count": 2.0, "note": "private-note", "photo": true}, PhotoData: []byte("private-image"), PhotoContentType: "image/png", MediaTosKey: "private-store"})
	bytes, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bytes), "private") || strings.Contains(string(bytes), "photo_url") {
		t.Fatal(string(bytes))
	}
	if view.HasPhoto || len(view.Payload) != 1 || view.Payload["count"] != 2.0 {
		t.Fatal(view)
	}
}
func TestLegacyTaskCannotBePatchedEvenToNumeric(t *testing.T) {
	for _, goal := range []string{GoalTimer, GoalCount, GoalPhoto} {
		t.Run(goal, func(t *testing.T) {
			store, mock := newTaskTestStore(t)
			mock.ExpectQuery("FROM `tasks`").WillReturnRows(taskRows(GoalPhoto))
			svc := &Service{store: store, id: toolMembership{}}
			err := svc.UpdateTask(context.Background(), 1, 100, 1, &TaskInput{GoalType: goal, GoalValue: 1})
			if err != ErrContentDisabled {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestPhotoTaskRejectedBeforeIdempotentReplay(t *testing.T) {
	store, mock := newTaskTestStore(t)
	mock.ExpectQuery("FROM `tasks`").WillReturnRows(taskRows(GoalPhoto))
	svc := &Service{store: store, id: toolMembership{}}
	if _, err := svc.SubmitCheckin(context.Background(), 1, 100, 1, &CheckinInput{Payload: map[string]any{"count": 1.0}}, "old-photo-key"); err != ErrContentDisabled {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
func TestNumericTaskUpdateHasSourceTypeCondition(t *testing.T) {
	store, mock := newTaskTestStore(t)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE `tasks`") + ".*goal_type IN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	if err := store.UpdateTask(context.Background(), 1, 100, map[string]any{"goal_type": GoalTimer}); err != ErrTaskNotFound {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
func TestTaskVisibilityDistinguishesUnavailableFromOperationalFailure(t *testing.T) {
	for _, goal := range []string{GoalPhoto, GoalTimer, GoalCount} {
		t.Run(goal, func(t *testing.T) {
			store, mock := newTaskTestStore(t)
			rows := taskRows(goal)
			mock.ExpectQuery("FROM `tasks`").WillReturnRows(rows)
			svc := &Service{store: store, id: toolMembership{}}
			ok, err := svc.TaskNotificationVisibility(context.Background(), 1, 100, 1)
			if ok || err != nil {
				t.Fatal("paused/retired task visible", ok, err)
			}
		})
	}
	failure := errors.New("db offline")
	svc := &Service{id: toolMembership{err: failure}}
	if ok, err := svc.TaskNotificationVisibility(context.Background(), 1, 100, 1); ok || err != failure {
		t.Fatal("operational failure swallowed", ok, err)
	}
}
