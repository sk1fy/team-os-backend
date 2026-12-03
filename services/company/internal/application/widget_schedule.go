package application

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/sk1fy/team-os-backend/services/company/internal/domain/schedule"
	"github.com/sk1fy/team-os-backend/services/company/internal/storage/db"
)

// WidgetScheduleInput is populated by Core after authenticating the SDK request.
type WidgetScheduleInput struct {
	SigningKeyID       string          `json:"-"`
	CompanyID          uuid.UUID       `json:"companyId"`
	InstallationID     uuid.UUID       `json:"installationId"`
	IntegrationID      uuid.UUID       `json:"integrationId"`
	AccountID          string          `json:"accountId"`
	UserID             string          `json:"userId"`
	CRMAdmin           bool            `json:"crmAdmin"`
	PrincipalExpiresAt time.Time       `json:"principalExpiresAt"`
	Timezone           string          `json:"timezone,omitempty"`
	Month              string          `json:"month,omitempty"`
	ID                 uuid.UUID       `json:"id,omitempty"`
	Limit              *int32          `json:"limit,omitempty"`
	Offset             int32           `json:"offset,omitempty"`
	Payload            json.RawMessage `json:"payload,omitempty"`
}

func (s *Service) WidgetSchedule(ctx context.Context, kind string, in WidgetScheduleInput) (json.RawMessage, error) {
	if !canonicalAmoEntryID(in.UserID) || !canonicalAmoEntryID(in.AccountID) || in.IntegrationID == uuid.Nil || in.InstallationID == uuid.Nil || in.CompanyID == uuid.Nil {
		return nil, validation("Некорректный субъект графика")
	}
	if !s.now().Before(in.PrincipalExpiresAt) || in.PrincipalExpiresAt.After(s.now().Add(15*time.Minute)) {
		return nil, forbidden("Срок авторизации истёк")
	}
	ctx, cancel := context.WithDeadline(ctx, in.PrincipalExpiresAt)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	switch kind {
	case "members", "templates", "exceptions":
		// Serialize calendar edits before locking the actor and affected employees.
		// The actor can also be a target, including in two concurrent batches.
		if err = q.LockAmoAccount(ctx, db.LockAmoAccountParams{Provider: amoWidgetProvider, ExternalAccountID: in.AccountID}); err != nil {
			return nil, err
		}
	}
	state, err := amoEntryCompanyStatus(ctx, q, in.AccountID)
	if err != nil {
		return nil, err
	}
	if state.State != "present" {
		if kind != "bootstrap" {
			return nil, conflict("Подключение компании недоступно")
		}
		result := "not_connected"
		if state.State == "blocked" {
			result = "ambiguous"
		}
		return json.Marshal(map[string]any{"state": result, "canRead": false, "canManage": false})
	}
	if state.CompanyID == nil || *state.CompanyID != in.CompanyID {
		return nil, conflict("Подключение компании изменилось")
	}
	row, err := q.WidgetScheduleActor(ctx, db.WidgetScheduleActorParams{CompanyID: in.CompanyID, AccountID: in.AccountID, ActorID: in.UserID})
	if isNoRows(err) {
		return nil, forbidden("Пользователь не подключён к графику")
	}
	if err != nil {
		return nil, err
	}
	actor := Actor{CompanyID: in.CompanyID, UserID: row.ID, Role: row.Role, SectionAccess: row.SectionAccess}
	if !canReadSchedule(actor) {
		return nil, forbidden("Раздел «График» недоступен")
	}
	manage := in.CRMAdmin && (actor.Role == "owner" || actor.Role == "admin")
	var result any
	switch kind {
	case "bootstrap", "month":
		result, err = s.widgetScheduleRead(ctx, q, kind, in, manage)
	default:
		if !manage {
			return nil, forbidden("Управление графиком недоступно")
		}
		if kind != "candidates" {
			granted, err := q.LockWidgetScheduleManageGrant(ctx, db.LockWidgetScheduleManageGrantParams{KeyID: in.SigningKeyID, CompanyID: in.CompanyID, InstallationID: in.InstallationID})
			if err != nil && !isNoRows(err) {
				return nil, err
			}
			if !granted {
				return nil, forbidden("Доступ установки к изменению графика отозван")
			}
		}
		result, err = s.widgetScheduleManage(ctx, q, actor, kind, in)
	}
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return raw, nil
}

type widgetEmployee struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}
type widgetUserSchedule struct {
	UserID   uuid.UUID       `json:"userId"`
	Template json.RawMessage `json:"template"`
}
type widgetException struct {
	ID     uuid.UUID `json:"id"`
	UserID uuid.UUID `json:"userId"`
	Date   string    `json:"date"`
	Type   string    `json:"type"`
	Start  *string   `json:"start,omitempty"`
	End    *string   `json:"end,omitempty"`
	Note   *string   `json:"note,omitempty"`
}

func widgetExceptionDTO(x ShiftException) widgetException {
	return widgetException(x)
}

func (s *Service) widgetScheduleRead(ctx context.Context, q *db.Queries, kind string, in WidgetScheduleInput, manage bool) (any, error) {
	staff, err := q.WidgetScheduleStaff(ctx, in.CompanyID)
	if err != nil {
		return nil, err
	}
	employees := []widgetEmployee{}
	schedules := []widgetUserSchedule{}
	visible := make(map[uuid.UUID]bool)
	for _, u := range staff {
		if !u.ShowInSchedule {
			continue
		}
		employees = append(employees, widgetEmployee{u.ID, u.Name})
		visible[u.ID] = true
		if len(u.Template) > 0 {
			schedules = append(schedules, widgetUserSchedule{u.ID, u.Template})
		}
	}
	if kind == "bootstrap" {
		var zone *string
		if validAccountTimezone(in.Timezone) {
			zone = &in.Timezone
		} else {
			bindings, err := q.ListDistributionBindings(ctx, in.CompanyID)
			if err != nil {
				return nil, err
			}
			for _, b := range bindings {
				if b.State == "active" && b.AccountID == in.AccountID && b.TimezoneFetchedAt.Valid && validAccountTimezone(b.AccountTimezone.String) {
					z := b.AccountTimezone.String
					zone = &z
					break
				}
			}
		}
		out := map[string]any{"state": "active", "canRead": true, "canManage": manage, "timezone": zone, "employees": employees}
		if manage {
			out["setup"] = map[string]any{"checkedAt": s.now(), "eligibleCount": len(staff), "includedCount": len(employees), "withTemplateCount": len(schedules)}
		}
		return out, nil
	}
	month, err := time.Parse("2006-01", in.Month)
	if err != nil {
		return nil, validation("Укажите месяц в формате ГГГГ-ММ")
	}
	rows, err := q.ListShiftExceptionsByMonth(ctx, db.ListShiftExceptionsByMonthParams{CompanyID: in.CompanyID, Date: month, Date_2: month.AddDate(0, 1, 0)})
	if err != nil {
		return nil, err
	}
	exceptions := []widgetException{}
	for _, x := range rows {
		if visible[x.UserID] {
			exceptions = append(exceptions, widgetExceptionDTO(exceptionFromDB(x)))
		}
	}
	return map[string]any{"month": in.Month, "schedules": schedules, "exceptions": exceptions}, nil
}

func widgetScheduleTarget(ctx context.Context, q *db.Queries, company, id uuid.UUID, includeHidden bool) (db.User, error) {
	u, err := q.GetUserForAccessUpdate(ctx, db.GetUserForAccessUpdateParams{CompanyID: company, ID: id})
	if err != nil && !isNoRows(err) {
		return db.User{}, err
	}
	if isNoRows(err) || u.Status != "active" || u.ExternalDeletedAt.Valid || (u.Role != "owner" && u.Role != "admin" && u.Role != "employee") || (!u.ShowInSchedule && !includeHidden) {
		return db.User{}, notFound("Сотрудник графика")
	}
	return u, nil
}

// Optional fields in a calendar change can be omitted. No field accepts JSON
// null: encoding/json otherwise silently decodes a null weekday as Monday (0).
func decodeScheduleChanges(raw json.RawMessage, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil || token == nil {
			return validation("Укажите корректные значения в изменении графика")
		}
	}
	return decodeRuntime(raw, out)
}

func (s *Service) widgetScheduleManage(ctx context.Context, q *db.Queries, actor Actor, kind string, in WidgetScheduleInput) (any, error) {
	switch kind {
	case "candidates":
		limit := int32(50)
		if in.Limit != nil {
			limit = *in.Limit
		}
		if limit < 1 || limit > 100 || in.Offset < 0 {
			return nil, validation("Некорректная страница")
		}
		rows, err := q.WidgetScheduleCandidates(ctx, db.WidgetScheduleCandidatesParams{CompanyID: actor.CompanyID, Limit: limit + 1, Offset: in.Offset})
		if err != nil {
			return nil, err
		}
		more := len(rows) > int(limit)
		if more {
			rows = rows[:limit]
		}
		items := make([]map[string]any, 0, len(rows))
		for _, u := range rows {
			items = append(items, map[string]any{"id": u.ID, "name": u.Name, "template": json.RawMessage(u.Template)})
		}
		return map[string]any{"items": items, "hasMore": more}, nil
	case "members", "templates":
		var req struct {
			Template schedule.Template `json:"template"`
		}
		if err := decodeScheduleChanges(in.Payload, &req); err != nil {
			return nil, err
		}
		t := req.Template
		if err := schedule.ValidateTemplate(t); err != nil {
			return nil, validation(err.Error())
		}
		if (t.Type == "week" && (t.On != 0 || t.Off != 0 || t.CycleStart != "")) || (t.Type == "cycle" && t.Days != nil) {
			return nil, validation("Параметры не соответствуют типу шаблона")
		}
		if len(t.Start) != 5 || len(t.End) != 5 || t.Start == t.End || (t.Type == "cycle" && t.On > math.MaxInt-t.Off) {
			return nil, validation("Некорректный интервал смены")
		}
		u, err := widgetScheduleTarget(ctx, q, actor.CompanyID, in.ID, kind == "members")
		if err != nil {
			return nil, err
		}
		if kind == "members" && !u.ShowInSchedule {
			if _, err = s.updateUser(ctx, actor, UpdateUserInput{ID: u.ID, SetShowInSchedule: true, ShowInSchedule: true}, q); err != nil {
				return nil, err
			}
		}
		raw, err := json.Marshal(t)
		if err != nil {
			return nil, err
		}
		row, err := q.UpsertSchedule(ctx, db.UpsertScheduleParams{CompanyID: actor.CompanyID, UserID: u.ID, Template: raw})
		if err != nil {
			return nil, err
		}
		out := map[string]any{"userId": row.UserID, "template": json.RawMessage(row.Template)}
		if kind == "members" {
			out["showInSchedule"] = true
		}
		return out, nil
	case "exceptions":
		var req []SaveShiftExceptionInput
		if err := decodeScheduleChanges(in.Payload, &req); err != nil {
			return nil, err
		}
		if len(req) == 0 {
			return nil, validation("Укажите изменения графика")
		}
		for _, x := range req {
			if _, err := widgetScheduleTarget(ctx, q, actor.CompanyID, x.UserID, false); err != nil {
				return nil, err
			}
			if x.Type == "work" && (len(dereference(x.Start)) != 5 || len(dereference(x.End)) != 5 || dereference(x.Start) == dereference(x.End)) {
				return nil, validation("Некорректный интервал смены")
			}
			if x.Type != "work" && (x.Start != nil || x.End != nil) {
				return nil, validation("Часы можно задать только для рабочей смены")
			}
		}
		saved, err := saveShiftExceptions(ctx, q, actor, req)
		if err != nil {
			return nil, err
		}
		out := make([]widgetException, len(saved))
		for i, x := range saved {
			out[i] = widgetExceptionDTO(x)
		}
		return out, nil
	default:
		return nil, validation("Неизвестная операция графика")
	}
}
