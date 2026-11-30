package task

import (
	"context"
	"errors"
	"fmt"
	"ifami/internal/pkg/httpx"
	"ifami/internal/pkg/logx"
	"math"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"
)

// streakWindowDays 连续天数最多向前追溯的窗口（种子期够用；更长留给 V2 重放）。
const streakWindowDays = 90

const MaxPhotoBytes = 5 << 20

// Membership 是 task 对 identity 模块的最小依赖（消费方定义接口，跨模块只走接口）。
type Membership interface {
	// RequireActive 校验 user 是 family 的 active 成员，返回 member_id 与 role。
	RequireActive(ctx context.Context, userID, familyID uint64) (memberID uint64, role string, err error)
	// RequireMember 校验 member_id 属于 family 且 active，返回成员 type 与 role。
	RequireMember(ctx context.Context, familyID, memberID uint64) (mtype, role string, err error)
	// MemberUserID 返回 real 成员的 user_id（触达需 openid，openid 需 user_id）。
	MemberUserID(ctx context.Context, familyID, memberID uint64) (uint64, error)
}

// Notifier 是 task 对 notify 模块的最小依赖（消费方定义接口，跨模块只走接口，硬性规则 6）。
type Notifier interface {
	CreateJob(ctx context.Context, in NotifyInput) (uint64, error)
}

// ImageSafety 是图片内容安全审核接口。拍照打卡原图入库前必须通过审核。
type ImageSafety interface {
	CheckImageSafety(ctx context.Context, data []byte) error
}

type NoopImageSafety struct{}

func (NoopImageSafety) CheckImageSafety(context.Context, []byte) error { return nil }

// NotifyInput 触达任务入参（对齐 notify.CreateJobInput，不 import notify 保持模块边界）。
type NotifyInput struct {
	FamilyID     uint64         `json:"family_id"`
	TargetUserID uint64         `json:"target_user_id"`
	Level        string         `json:"level"`
	Payload      map[string]any `json:"payload"`
	BusinessKey  string         `json:"business_key"`
}

// 触达级别（对齐 notify 模块常量，术语表 wiki/product/glossary.md）。
const (
	levelStrong = "strong"
	levelMedium = "medium"
	levelWeak   = "weak"
)

// Service 是 task 模块业务层，也是其他模块调用本模块的唯一入口。
type Service struct {
	store  *Store
	id     Membership
	notify Notifier
	safety ImageSafety
}

func NewService(store *Store, id Membership, notify Notifier, safety ...ImageSafety) *Service {
	checker := ImageSafety(NoopImageSafety{})
	if len(safety) > 0 && safety[0] != nil {
		checker = safety[0]
	}
	return &Service{store: store, id: id, notify: notify, safety: checker}
}

// ---- 对外 DTO ----

// TaskInput 创建/更新打卡任务的入参。
type TaskInput struct {
	Name          string `json:"name"`
	GoalType      string `json:"goal_type"`
	GoalValue     int    `json:"goal_value"`
	Freq          string `json:"freq"`
	WeeklyTarget  int    `json:"weekly_target"` // freq=weekly 时：每周完成 N 次
	ChildMemberID uint64 `json:"child_member_id"`
	OwnerMemberID uint64 `json:"owner_member_id"`
	RemindTime    string `json:"remind_time"` // HH:MM，空=不提醒
}

// TaskView 任务视图（列表带连续天数与今日状态，供打卡页直接渲染）。
type TaskView struct {
	TaskID        uint64 `json:"task_id"`
	ChildMemberID uint64 `json:"child_member_id"`
	Name          string `json:"name"`
	GoalType      string `json:"goal_type"`
	GoalValue     int    `json:"goal_value"`
	Freq          string `json:"freq"`
	WeeklyTarget  int    `json:"weekly_target"`
	OwnerMemberID uint64 `json:"owner_member_id"`
	RemindTime    string `json:"remind_time"`
	StreakDays    int    `json:"streak_days"`
	TodayChecked  bool   `json:"today_checked"`
}

// CheckinInput 打卡提交入参。
type CheckinInput struct {
	Payload        map[string]any `json:"payload"`
	MediaTosKey    string         `json:"media_tos_key"`
	SubmitMemberID uint64         `json:"submit_member_id"`
}

type PhotoInput struct {
	Data           []byte
	ContentType    string
	SubmitMemberID uint64
	IdempotencyKey string
}

// SubmitResult 打卡提交结果。
type SubmitResult struct {
	CheckinID  uint64 `json:"checkin_id"`
	StreakDays int    `json:"streak_days"`
	GoalHit    bool   `json:"goal_hit"`
}

// CheckinView 打卡记录视图（进步曲线数据源）。
type CheckinView struct {
	CheckinID      uint64         `json:"checkin_id"`
	TaskID         uint64         `json:"task_id"`
	ChildMemberID  uint64         `json:"child_member_id"`
	SubmitMemberID uint64         `json:"submit_member_id"`
	Payload        map[string]any `json:"payload"`
	MediaTosKey    string         `json:"media_tos_key"`
	HasPhoto       bool           `json:"has_photo"`
	PhotoURL       string         `json:"photo_url,omitempty"`
	CreatedAt      string         `json:"created_at"`
}

// ---- 任务 CRUD ----

// CreateTask 创建打卡任务（admin/parent）。
func (s *Service) CreateTask(ctx context.Context, userID, familyID uint64, in *TaskInput) (uint64, error) {
	if err := s.requireWriter(ctx, userID, familyID); err != nil {
		return 0, err
	}
	t, err := s.buildTask(ctx, familyID, in)
	if err != nil {
		return 0, err
	}
	if err := s.store.CreateTask(ctx, t); err != nil {
		return 0, err
	}
	return t.TaskID, nil
}

// ListTasks 列家庭任务，附带连续天数与今日状态（任意 active 成员可读）。
func (s *Service) ListTasks(ctx context.Context, userID, familyID uint64) ([]TaskView, error) {
	if _, _, err := s.id.RequireActive(ctx, userID, familyID); err != nil {
		return nil, err
	}
	rows, err := s.store.ListTasks(ctx, familyID)
	if err != nil {
		return nil, err
	}
	// 一次拉取窗口内全部打卡，按任务分组算 streak / 今日状态（避免 N+1）。
	now := time.Now().UTC()
	localNow := now.In(appLocation)
	start := appDayStartUTC(localNow).AddDate(0, 0, -streakWindowDays)
	end := appDayStartUTC(localNow).AddDate(0, 0, 1)
	checkins, err := s.store.ListCheckinsByFamily(ctx, familyID, start, end, 0)
	if err != nil {
		return nil, err
	}
	byTask := map[uint64][]Checkin{}
	for i := range checkins {
		byTask[checkins[i].TaskID] = append(byTask[checkins[i].TaskID], checkins[i])
	}
	today := localNow.Format("2006-01-02")
	views := make([]TaskView, 0, len(rows))
	for i := range rows {
		dates := map[string]bool{}
		for _, c := range byTask[rows[i].TaskID] {
			dates[c.CreatedAt.In(appLocation).Format("2006-01-02")] = true
		}
		views = append(views, TaskView{
			TaskID:        rows[i].TaskID,
			ChildMemberID: rows[i].ChildMemberID,
			Name:          rows[i].Name,
			GoalType:      rows[i].GoalType,
			GoalValue:     rows[i].GoalValue,
			Freq:          rows[i].Freq,
			WeeklyTarget:  rows[i].WeeklyTarget,
			OwnerMemberID: rows[i].OwnerMemberID,
			RemindTime:    rows[i].RemindTime,
			StreakDays:    calcStreak(dates, localNow),
			TodayChecked:  dates[today],
		})
	}
	return views, nil
}

// UpdateTask 更新任务（admin/parent）。
func (s *Service) UpdateTask(ctx context.Context, userID, familyID, taskID uint64, in *TaskInput) error {
	if err := s.requireWriter(ctx, userID, familyID); err != nil {
		return err
	}
	source, err := s.store.FindTask(ctx, familyID, taskID)
	if err != nil {
		return err
	}
	if source == nil {
		return ErrTaskNotFound
	}
	if source.GoalType == GoalPhoto {
		return ErrContentDisabled
	}
	t, err := s.buildTask(ctx, familyID, in)
	if err != nil {
		return err
	}
	updates := map[string]any{
		"name":            t.Name,
		"goal_type":       t.GoalType,
		"goal_value":      t.GoalValue,
		"freq":            t.Freq,
		"weekly_target":   t.WeeklyTarget,
		"child_member_id": t.ChildMemberID,
		"owner_member_id": t.OwnerMemberID,
		"remind_time":     t.RemindTime,
	}
	return s.store.UpdateTask(ctx, taskID, familyID, updates)
}

// DeleteTask 软删任务（admin/parent）。
func (s *Service) DeleteTask(ctx context.Context, userID, familyID, taskID uint64) error {
	if err := s.requireWriter(ctx, userID, familyID); err != nil {
		return err
	}
	return s.store.RemoveTask(ctx, familyID, taskID)
}

// ---- 打卡提交 ----

// SubmitCheckin 提交打卡（admin/parent/grandparent 可提交/代打），写事件流，幂等。
func (s *Service) SubmitCheckin(ctx context.Context, userID, familyID, taskID uint64, in *CheckinInput, idempotencyKey string) (*SubmitResult, error) {
	actorMemberID, _, err := s.id.RequireActive(ctx, userID, familyID)
	if err != nil {
		return nil, err
	}
	task, err := s.store.FindTask(ctx, familyID, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrTaskNotFound
	}

	if !validGoalType(task.GoalType) {
		return nil, ErrContentDisabled
	}
	if in.MediaTosKey != "" {
		return nil, ErrBadGoal
	}
	if err := validatePayload(task.GoalType, in.Payload, in.MediaTosKey); err != nil {
		return nil, err
	}
	// 幂等：同 key 已存在直接返回（含连续天数）。
	if idempotencyKey != "" {
		if existing, err := s.store.FindCheckinByIdempotency(ctx, familyID, idempotencyKey); err != nil {
			return nil, err
		} else if existing != nil {
			streak, _ := s.streakDays(ctx, familyID, existing.TaskID)
			return &SubmitResult{CheckinID: existing.CheckinID, StreakDays: streak}, nil
		}
	}

	// 实际提交人：默认当前成员；显式传时必须是 real 成员（代打）。
	submitMemberID := in.SubmitMemberID
	if submitMemberID == 0 {
		submitMemberID = actorMemberID
	} else if mtype, _, err := s.id.RequireMember(ctx, familyID, submitMemberID); err != nil {
		return nil, err
	} else if mtype != memberTypeReal {
		return nil, ErrOwnerRequired
	}

	hit := goalHit(task.GoalType, task.GoalValue, in.Payload)

	c := &Checkin{
		TaskID:         taskID,
		FamilyID:       familyID,
		ChildMemberID:  task.ChildMemberID,
		SubmitMemberID: submitMemberID,
		Payload:        in.Payload,
		MediaTosKey:    in.MediaTosKey,
		IdempotencyKey: idempotencyKey,
		Status:         StatusActive,
	}
	events := []Event{{Type: EventCheckinDone}}
	if hit {
		events = append(events, Event{Type: EventGoalHit})
	}
	if err := s.store.CreateCheckinWithEvents(ctx, c, events); err != nil {
		// 并发重复提交：唯一键冲突，回查已有记录返回。
		if errors.Is(err, gorm.ErrDuplicatedKey) && idempotencyKey != "" {
			if existing, e2 := s.store.FindCheckinByIdempotency(ctx, familyID, idempotencyKey); e2 == nil && existing != nil {
				streak, _ := s.streakDays(ctx, familyID, existing.TaskID)
				return &SubmitResult{CheckinID: existing.CheckinID, StreakDays: streak}, nil
			}
		}
		return nil, err
	}

	streak, err := s.streakDays(ctx, familyID, taskID)
	if err != nil {
		streak = 0
	}
	if streak > 0 && streak%7 == 0 {
		// 连续 7 天倍数里程碑：写 streak 事件（事实陈述，非激励）。
		ref := c.CheckinID
		_ = s.store.CreateEvents(ctx, []Event{{FamilyID: familyID, Type: EventStreak, RefID: &ref}})
	}
	return &SubmitResult{CheckinID: c.CheckinID, StreakDays: streak, GoalHit: hit}, nil
}

// SubmitPhotoCheckin is a retired public capability; no image is parsed or stored.
func (s *Service) SubmitPhotoCheckin(ctx context.Context, userID, familyID, taskID uint64, in *PhotoInput) (*SubmitResult, error) {
	if _, _, err := s.id.RequireActive(ctx, userID, familyID); err != nil {
		return nil, err
	}
	return nil, ErrContentDisabled
}

func (s *Service) submitPhotoCheckinLegacy(ctx context.Context, userID, familyID, taskID uint64, in *PhotoInput) (*SubmitResult, error) {
	actorMemberID, _, err := s.id.RequireActive(ctx, userID, familyID)
	if err != nil {
		return nil, err
	}
	task, err := s.store.FindTask(ctx, familyID, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrTaskNotFound
	}
	if task.GoalType != GoalPhoto {
		return nil, ErrBadGoal
	}
	in.ContentType = strings.ToLower(strings.TrimSpace(in.ContentType))
	if len(in.Data) == 0 || len(in.Data) > MaxPhotoBytes {
		return nil, ErrBadGoal
	}
	detectedContentType := strings.ToLower(strings.TrimSpace(http.DetectContentType(in.Data)))
	if !validPhotoContentType(detectedContentType) {
		return nil, ErrBadGoal
	}
	in.ContentType = detectedContentType
	checker := s.safety
	if checker == nil {
		checker = NoopImageSafety{}
	}
	if err := checker.CheckImageSafety(ctx, in.Data); err != nil {
		logx.Warn(ctx, "legacy_operation", "message", logx.Format("[task] 拍照打卡图片内容安全审核未通过 task=%d err=%v", taskID, err))
		return nil, ErrImageUnsafe
	}
	if in.IdempotencyKey != "" {
		if existing, err := s.store.FindCheckinByIdempotency(ctx, familyID, in.IdempotencyKey); err != nil {
			return nil, err
		} else if existing != nil {
			streak, _ := s.streakDays(ctx, familyID, existing.TaskID)
			return &SubmitResult{CheckinID: existing.CheckinID, StreakDays: streak}, nil
		}
	}
	submitMemberID := in.SubmitMemberID
	if submitMemberID == 0 {
		submitMemberID = actorMemberID
	} else if mtype, _, err := s.id.RequireMember(ctx, familyID, submitMemberID); err != nil {
		return nil, err
	} else if mtype != memberTypeReal {
		return nil, ErrOwnerRequired
	}
	c := &Checkin{
		TaskID:           taskID,
		FamilyID:         familyID,
		ChildMemberID:    task.ChildMemberID,
		SubmitMemberID:   submitMemberID,
		Payload:          map[string]any{"photo": true, "content_type": in.ContentType, "bytes": len(in.Data)},
		MediaTosKey:      "mysql://checkins/photo_data",
		PhotoData:        in.Data,
		PhotoContentType: in.ContentType,
		IdempotencyKey:   in.IdempotencyKey,
		Status:           StatusActive,
	}
	if err := s.store.CreateCheckinWithEvents(ctx, c, []Event{{Type: EventCheckinDone}}); err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) && in.IdempotencyKey != "" {
			if existing, e2 := s.store.FindCheckinByIdempotency(ctx, familyID, in.IdempotencyKey); e2 == nil && existing != nil {
				streak, _ := s.streakDays(ctx, familyID, existing.TaskID)
				return &SubmitResult{CheckinID: existing.CheckinID, StreakDays: streak}, nil
			}
		}
		return nil, err
	}
	streak, err := s.streakDays(ctx, familyID, taskID)
	if err != nil {
		streak = 0
	}
	return &SubmitResult{CheckinID: c.CheckinID, StreakDays: streak, GoalHit: true}, nil
}

// ListCheckinsByTask 列任务打卡记录（进步曲线：只和自己比，ADR-004）。
func (s *Service) ListCheckinsByTask(ctx context.Context, userID, familyID, taskID uint64) ([]CheckinView, error) {
	if _, _, err := s.id.RequireActive(ctx, userID, familyID); err != nil {
		return nil, err
	}
	task, err := s.store.FindTask(ctx, familyID, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrTaskNotFound
	}
	rows, err := s.store.ListCheckinsByTask(ctx, familyID, taskID)
	if err != nil {
		return nil, err
	}
	views := make([]CheckinView, 0, len(rows))
	for i := range rows {
		views = append(views, toCheckinView(&rows[i]))
	}
	return views, nil
}

// ListCheckinsByFamily 按时间窗口批量列家庭打卡记录，供周报/时间线聚合使用，避免按任务逐个查询。
func (s *Service) ListCheckinsByFamily(ctx context.Context, userID, familyID uint64, start, end time.Time, childID uint64) ([]CheckinView, error) {
	if _, _, err := s.id.RequireActive(ctx, userID, familyID); err != nil {
		return nil, err
	}
	if !end.After(start) {
		return nil, ErrBadParam
	}
	rows, err := s.store.ListCheckinsByFamily(ctx, familyID, start, end, childID)
	if err != nil {
		return nil, err
	}
	views := make([]CheckinView, 0, len(rows))
	for i := range rows {
		views = append(views, toCheckinView(&rows[i]))
	}
	return views, nil
}

// DeleteCheckin 软删打卡记录：管理员可删家庭内任意记录，提交人可删自己提交的记录。
func (s *Service) DeleteCheckin(ctx context.Context, userID, familyID, checkinID uint64) error {
	actorMemberID, role, err := s.id.RequireActive(ctx, userID, familyID)
	if err != nil {
		return err
	}
	c, err := s.store.FindCheckin(ctx, familyID, checkinID)
	if err != nil {
		return err
	}
	if c == nil {
		return ErrCheckinNotFound
	}
	if role != roleAdmin && c.SubmitMemberID != actorMemberID {
		return ErrForbidden
	}
	return s.store.RemoveCheckinWithEvent(ctx, familyID, checkinID, actorMemberID)
}

func (s *Service) CheckinPhoto(ctx context.Context, userID, familyID, checkinID uint64) ([]byte, string, error) {
	if _, _, err := s.id.RequireActive(ctx, userID, familyID); err != nil {
		return nil, "", err
	}
	return nil, "", ErrContentDisabled
}

// ---- 内部辅助 ----

// RemindDue 打卡提醒扫描（R3.3，Worker 每 30s 调用）：到点未完成的任务给责任父母发中等触达。
// 幂等：business_key = checkin:<task_id>:<YYYY-MM-DD>，同一天只发一次（notify 按 key 去重）。
// 提醒时间按东八区家庭日历日解释：用户在小程序填 20:00，上海时间 20:00 后触发。
func (s *Service) RemindDue(ctx context.Context, now time.Time) error {
	if s.notify == nil {
		return nil
	}
	rows, err := s.store.ListRemindableTasks(ctx)
	if err != nil {
		return err
	}
	localNow := now.In(appLocation)
	dateKey := localNow.Format("2006-01-02")
	hhmm := localNow.Format("15:04")
	for i := range rows {
		t := &rows[i]
		if !validGoalType(t.GoalType) {
			continue
		}
		if !taskOccursOn(t.Freq, localNow) {
			continue
		}
		if t.RemindTime > hhmm {
			continue // 未到提醒时间
		}
		checked, err := s.store.HasCheckinOn(ctx, t.FamilyID, t.TaskID, appDayStartUTC(localNow))
		if err != nil {
			logx.Error(ctx, "legacy_operation", "message", logx.Format("[task] 提醒扫描查打卡失败 task=%d err=%v", t.TaskID, err))
			continue
		}
		if checked {
			continue // 今天已打卡，不提醒
		}
		// 「每周 N 次」任务按自然周累计完成次数判定：达标后不再提醒（R3.3）。
		if t.Freq == FreqWeekly && t.WeeklyTarget > 0 {
			n, err := s.store.CountCheckinsSince(ctx, t.FamilyID, t.TaskID, appWeekStartUTC(localNow))
			if err != nil {
				logx.Error(ctx, "legacy_operation", "message", logx.Format("[task] 周完成次数统计失败 task=%d err=%v", t.TaskID, err))
				continue
			}
			if n >= int64(t.WeeklyTarget) {
				continue
			}
		}
		userID, err := s.id.MemberUserID(ctx, t.FamilyID, t.OwnerMemberID)
		if err != nil {
			logx.Warn(ctx, "legacy_operation", "message", logx.Format("[task] 触达解析 owner user_id 失败 task=%d err=%v", t.TaskID, err))
			continue
		}
		if _, err := s.notify.CreateJob(ctx, NotifyInput{
			FamilyID:     t.FamilyID,
			TargetUserID: userID,
			Level:        levelMedium,
			Payload: map[string]any{
				"type":            "checkin_reminder",
				"task":            t.Name,
				"title":           t.Name,
				"time_text":       t.RemindTime,
				"task_id":         t.TaskID,
				"child_member_id": t.ChildMemberID,
				"page":            "pages/daka/index",
			},
			BusinessKey: fmt.Sprintf("checkin:%d:%s", t.TaskID, dateKey),
		}); err != nil {
			logx.Error(ctx, "legacy_operation", "message", logx.Format("[task] 创建提醒触达失败 task=%d err=%v", t.TaskID, err))
		}
	}
	return nil
}

// requireWriter 校验用户是该家庭的 admin（任务录入权限，见 roles.md）。
func (s *Service) requireWriter(ctx context.Context, userID, familyID uint64) error {
	_, role, err := s.id.RequireActive(ctx, userID, familyID)
	if err != nil {
		return err
	}
	if role != roleAdmin {
		return ErrForbidden
	}
	return nil
}

// buildTask 校验入参并构造任务：孩子必须是虚拟成员，责任人必须是家庭成员。
func (s *Service) buildTask(ctx context.Context, familyID uint64, in *TaskInput) (*Task, error) {
	if in.GoalType == GoalPhoto {
		return nil, ErrContentDisabled
	}
	if in.Name == "" || !validGoalType(in.GoalType) {
		return nil, ErrBadGoal
	}
	if in.GoalType != GoalPhoto && in.GoalValue <= 0 {
		return nil, ErrBadGoal
	}
	if in.Freq == "" {
		in.Freq = FreqDaily
	}
	if in.Freq != FreqDaily && in.Freq != FreqWeekdays && in.Freq != FreqWeekly {
		return nil, ErrBadGoal
	}
	if in.Freq == FreqWeekly && in.WeeklyTarget < 1 {
		return nil, ErrBadGoal
	}
	if in.RemindTime != "" {
		if _, err := time.Parse("15:04", in.RemindTime); err != nil {
			return nil, ErrBadGoal
		}
	}
	mtype, _, err := s.id.RequireMember(ctx, familyID, in.ChildMemberID)
	if err != nil {
		return nil, err
	}
	if mtype != memberTypeVirtual {
		return nil, ErrChildRequired
	}
	ownerType, _, err := s.id.RequireMember(ctx, familyID, in.OwnerMemberID)
	if err != nil {
		return nil, err
	}
	if ownerType != memberTypeReal {
		return nil, ErrOwnerRequired
	}
	return &Task{
		FamilyID:      familyID,
		ChildMemberID: in.ChildMemberID,
		Name:          in.Name,
		GoalType:      in.GoalType,
		GoalValue:     in.GoalValue,
		Freq:          in.Freq,
		WeeklyTarget:  in.WeeklyTarget,
		OwnerMemberID: in.OwnerMemberID,
		RemindTime:    in.RemindTime,
		Status:        StatusActive,
	}, nil
}

// streakDays 计算任务当前连续打卡天数。
func (s *Service) streakDays(ctx context.Context, familyID, taskID uint64) (int, error) {
	now := time.Now().UTC()
	localNow := now.In(appLocation)
	start := appDayStartUTC(localNow).AddDate(0, 0, -streakWindowDays)
	end := appDayStartUTC(localNow).AddDate(0, 0, 1)
	rows, err := s.store.ListCheckinDatesByTask(ctx, familyID, taskID, start, end)
	if err != nil {
		return 0, err
	}
	dates := map[string]bool{}
	for i := range rows {
		dates[rows[i].In(appLocation).Format("2006-01-02")] = true
	}
	return calcStreak(dates, localNow), nil
}

// calcStreak 从家庭日历今天起向前数连续有打卡的天数；今天未打卡不算断签。
func calcStreak(dates map[string]bool, now time.Time) int {
	d := dateOnly(now.In(appLocation))
	if !dates[d.Format("2006-01-02")] {
		d = d.AddDate(0, 0, -1)
	}
	n := 0
	for dates[d.Format("2006-01-02")] {
		n++
		d = d.AddDate(0, 0, -1)
	}
	return n
}

func validGoalType(t string) bool {
	return t == GoalTimer || t == GoalCount
}

func validPhotoContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	return ct == "image/jpeg" || ct == "image/png"
}

// validatePayload 校验打卡负载与任务目标类型匹配。
func validatePayload(goalType string, payload map[string]any, mediaTosKey string) error {
	if !validGoalType(goalType) || mediaTosKey != "" || len(payload) == 0 {
		return ErrBadGoal
	}
	for key, value := range payload {
		if key != "seconds" && key != "count" {
			return ErrBadGoal
		}
		v, ok := value.(float64)
		if !ok || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return ErrBadGoal
		}
	}
	return nil
}

// Only numeric tool facts leave this module; historical UGC remains stored but unavailable.
func numericPayload(payload map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"seconds", "count"} {
		if v, ok := payload[key].(float64); ok && v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			out[key] = v
		}
	}
	return out
}

func payloadSeconds(payload map[string]any) float64 {
	v, _ := payload["seconds"].(float64)
	return v
}

func payloadCount(payload map[string]any) float64 {
	v, _ := payload["count"].(float64)
	return v
}

// goalHit 判断本次是否达成目标（count/timer 达到 goal_value；photo 无量化目标）。
func goalHit(goalType string, goalValue int, payload map[string]any) bool {
	switch goalType {
	case GoalCount:
		v := payloadCount(payload)
		return goalValue > 0 && int(v) >= goalValue
	case GoalTimer:
		v := payloadSeconds(payload)
		return goalValue > 0 && int(v) >= goalValue*60 // goal_value 单位=分钟，payload.seconds 单位=秒
	}
	return false
}

func toCheckinView(c *Checkin) CheckinView {
	hasPhoto := false
	return CheckinView{
		CheckinID:      c.CheckinID,
		TaskID:         c.TaskID,
		ChildMemberID:  c.ChildMemberID,
		SubmitMemberID: c.SubmitMemberID,
		Payload:        numericPayload(c.Payload),
		MediaTosKey:    "",
		HasPhoto:       hasPhoto,
		PhotoURL:       photoURL(c.CheckinID, hasPhoto),
		CreatedAt:      c.CreatedAt.UTC().Format(time.RFC3339),
	}
}

func photoURL(checkinID uint64, ok bool) string {
	if !ok {
		return ""
	}
	return fmt.Sprintf("/v1/checkins/%d/photo", checkinID)
}

var appLocation = time.FixedZone("Asia/Shanghai", 8*60*60)

func taskOccursOn(freq string, localNow time.Time) bool {
	if freq != FreqWeekdays {
		return true
	}
	w := localNow.Weekday()
	return w != time.Saturday && w != time.Sunday
}

func appDayStartUTC(localNow time.Time) time.Time {
	local := localNow.In(appLocation)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, appLocation).UTC()
}

func appWeekStartUTC(localNow time.Time) time.Time {
	localStart := appDayStartUTC(localNow).In(appLocation)
	daysFromMonday := (int(localStart.Weekday()) + 6) % 7 // Sunday=0 → 6, Monday=1 → 0 …
	return localStart.AddDate(0, 0, -daysFromMonday).UTC()
}

// dateOnly 归一化到 UTC 当天 00:00（streak/窗口边界用）。
func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// weekStart 返回本周（自然周）周一 00:00 UTC。周完成次数「每周 N 次」判定用。
func weekStart(t time.Time) time.Time {
	d := dateOnly(t)
	daysFromMonday := (int(d.Weekday()) + 6) % 7 // Sunday=0 → 6, Monday=1 → 0 …
	return d.AddDate(0, 0, -daysFromMonday)
}

// TaskNotificationVisibility is consumed by notify through an interface, never cross-table SQL.
func (s *Service) TaskNotificationVisibility(ctx context.Context, userID, familyID, taskID uint64) (bool, error) {
	if _, _, err := s.id.RequireActive(ctx, userID, familyID); err != nil {
		var e *httpx.Err
		if errors.As(err, &e) && e.HTTP == 403 && (e.Code == 1005 || e.Code == 1014) {
			return false, nil
		}
		return false, err
	}
	task, err := s.store.FindTask(ctx, familyID, taskID)
	if err != nil {
		return false, err
	}
	return task != nil && validGoalType(task.GoalType) && task.RemindTime != "", nil
}
