package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"ifami/internal/pkg/httpx"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type toolHTTPMember struct{}

func (toolHTTPMember) RequireActive(_ context.Context, uid, fid uint64) (uint64, string, error) {
	if uid != 1 || fid != 100 {
		return 0, "", &httpx.Err{Code: 1005, HTTP: 403, Message: "denied"}
	}
	return 20, roleAdmin, nil
}
func (toolHTTPMember) RequireMember(_ context.Context, fid, mid uint64) (string, string, error) {
	if fid == 100 && mid == 10 {
		return "virtual", "child", nil
	}
	return "real", roleAdmin, nil
}
func (toolHTTPMember) MemberUserID(context.Context, uint64, uint64) (uint64, error) { return 1, nil }

type toolHTTPSessions struct{}

func (toolHTTPSessions) Create(context.Context, string, uint64) error { return nil }
func (toolHTTPSessions) UserID(_ context.Context, token string) (uint64, bool, error) {
	return 1, token == "admin", nil
}
func mysqlToolStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN required")
	}
	cfg, err := mysqlDriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MultiStatements = true
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ifami_tool_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE " + name); _ = admin.Close() })
	cfg.DBName = name
	gdb, err := gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	db, _ := gdb.DB()
	t.Cleanup(func() { _ = db.Close() })
	files, _ := filepath.Glob("../../migrations/*.up.sql")
	for _, p := range files {
		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(body)); err != nil {
			t.Fatal(p, err)
		}
	}
	return NewStore(gdb)
}
func TestMySQLToolHTTPBlocksContentPreservesHistoricalData(t *testing.T) {
	store := mysqlToolStore(t)
	svc := &Service{store: store, id: toolHTTPMember{}}
	for _, task := range []*Task{{TaskID: 5, FamilyID: 100, ChildMemberID: 10, OwnerMemberID: 20, Name: "旧任务", GoalType: GoalPhoto, Freq: FreqDaily, Status: StatusActive}, {TaskID: 7, FamilyID: 100, ChildMemberID: 10, OwnerMemberID: 20, Name: "计数", GoalType: GoalCount, GoalValue: 1, Freq: FreqDaily, Status: StatusActive, RemindTime: "20:00"}} {
		if err := store.db.Create(task).Error; err != nil {
			t.Fatal(err)
		}
	}
	old := &Checkin{CheckinID: 55, TaskID: 5, FamilyID: 100, ChildMemberID: 10, SubmitMemberID: 20, Payload: map[string]any{"photo": true, "note": "legacy-note"}, PhotoData: []byte("legacy-image"), PhotoContentType: "image/png", MediaTosKey: "legacy-store", IdempotencyKey: "old-photo", Status: StatusActive, CreatedAt: time.Now().Add(-48 * time.Hour)}
	if err := store.db.Create(old).Error; err != nil {
		t.Fatal(err)
	}
	notifier := &fakeTaskNotifier{}
	svc.notify = notifier
	local := time.Now().In(appLocation)
	when := time.Date(local.Year(), local.Month(), local.Day(), 20, 30, 0, 0, appLocation)
	if err := svc.RemindDue(context.Background(), when); err != nil {
		t.Fatal(err)
	}
	if len(notifier.jobs) != 1 || notifier.jobs[0].Payload["task_id"] != uint64(7) {
		t.Fatal("retired task produced reminder", notifier.jobs)
	}
	h := server.New()
	NewHandler(svc, toolHTTPSessions{}).Register(h.Group("/v1"))
	request := func(method, path, token string, fid uint64, body string, key string) (int, map[string]any) {
		t.Helper()
		var b *ut.Body
		if body != "" {
			b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
		}
		resp := ut.PerformRequest(h.Engine, method, path, b, ut.Header{Key: "Authorization", Value: "Bearer " + token}, ut.Header{Key: "X-Family-Id", Value: fmt.Sprint(fid)}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Idempotency-Key", Value: key})
		var result map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
			t.Fatal(resp.Body.String(), err)
		}
		return resp.Code, result
	}
	for _, path := range []string{"/v1/tasks/5/checkins/photo", "/v1/checkins/55/photo"} {
		method := "GET"
		if strings.Contains(path, "/tasks/") {
			method = "POST"
		}
		status, r := request(method, path, "admin", 100, "", "")
		if status != 410 || r["code"] != float64(3010) {
			t.Fatal(status, r)
		}
		status, _ = request(method, path, "expired", 100, "", "")
		if status != 401 {
			t.Fatal(status)
		}
		status, _ = request(method, path, "admin", 200, "", "")
		if status != 403 {
			t.Fatal(status)
		}
	}
	for _, goal := range []string{GoalPhoto, GoalTimer, GoalCount} {
		status, r := request("PATCH", "/v1/tasks/5", "admin", 100, `{"goal_type":"`+goal+`","goal_value":1}`, "")
		if status != 410 || r["code"] != float64(3010) {
			t.Fatal(status, r)
		}
	}
	_, r := request("POST", "/v1/tasks/5/checkins", "admin", 100, `{"payload":{"count":1}}`, "old-photo")
	if r["code"] != float64(3010) {
		t.Fatal(r)
	}
	_, r = request("POST", "/v1/tasks/7/checkins", "admin", 100, `{"payload":{"count":1,"text":"new-note"}}`, "new-content")
	if r["code"] != float64(3008) {
		t.Fatal(r)
	}
	_, r = request("POST", "/v1/tasks/7/checkins", "admin", 100, `{"payload":{"count":1}}`, "numeric")
	if r["code"] != float64(0) {
		t.Fatal(r)
	}
	first := r["data"].(map[string]any)["checkin_id"]
	_, r = request("POST", "/v1/tasks/7/checkins", "admin", 100, `{"payload":{"count":1}}`, "numeric")
	if r["data"].(map[string]any)["checkin_id"] != first {
		t.Fatal("idempotency changed")
	}
	if visible, err := svc.TaskNotificationVisibility(context.Background(), 1, 100, 7); err != nil || !visible {
		t.Fatal(visible, err)
	}
	if err := store.UpdateTask(context.Background(), 5, 100, map[string]any{"goal_type": GoalTimer}); err != ErrTaskNotFound {
		t.Fatal("conditional source guard missing", err)
	}
	_, r = request("GET", "/v1/checkins?start=2000-01-01&end=2099-01-01", "admin", 100, "", "")
	data, _ := json.Marshal(r)
	if strings.Contains(string(data), "legacy-") || strings.Contains(string(data), "photo_url") {
		t.Fatal("historical content escaped DTO", string(data))
	}
	status, _ := request("DELETE", "/v1/tasks/5", "admin", 100, "", "")
	if status != 200 {
		t.Fatal(status)
	}
	var persisted Checkin
	if err := store.db.First(&persisted, 55).Error; err != nil || string(persisted.PhotoData) != "legacy-image" {
		t.Fatal("historical image changed", err)
	}
	_, r = request("GET", "/v1/tasks", "admin", 100, "", "")
	for _, row := range r["data"].([]any) {
		if row.(map[string]any)["task_id"] == float64(5) {
			t.Fatal("archived task unexpectedly exported")
		}
	}
	var n int64
	store.db.Model(&Checkin{}).Count(&n)
	if n != 2 {
		t.Fatal("unexpected writes", n)
	}
}
