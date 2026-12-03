package application

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/sk1fy/team-os-backend/services/company/internal/corebridge"
	"github.com/sk1fy/team-os-backend/services/company/internal/storage/db"
)

type WidgetSetupInput struct {
	corebridge.Scope
	UserID             string    `json:"userId"`
	PrincipalExpiresAt time.Time `json:"principalExpiresAt"`
	CRMAdmin           bool      `json:"crmAdmin"`
	GroupID            uuid.UUID `json:"groupId,omitempty"`
	RuleID             uuid.UUID `json:"ruleId,omitempty"`
}

func widgetSetupBinding(ctx context.Context, q *db.Queries, in WidgetSetupInput) (db.DistributionBinding, error) {
	state, err := amoEntryCompanyStatus(ctx, q, in.AccountID)
	if err != nil {
		return db.DistributionBinding{}, err
	}
	if state.State != "present" || state.CompanyID == nil || *state.CompanyID != in.CompanyID {
		return db.DistributionBinding{}, conflict("Компания подключения не совпадает")
	}
	b, err := q.GetDistributionBinding(ctx, db.GetDistributionBindingParams{CompanyID: in.CompanyID, ID: in.BindingID})
	if err != nil && !isNoRows(err) {
		return b, err
	}
	if isNoRows(err) || b.State != "active" || bindingScope(b) != in.Scope {
		return b, forbidden("Нет доступа к подключению")
	}
	if b.MappingRevision != b.MappingAckRevision {
		actor, err := q.WidgetScheduleActor(ctx, db.WidgetScheduleActorParams{CompanyID: in.CompanyID, AccountID: in.AccountID, ActorID: in.UserID})
		if err != nil && !isNoRows(err) {
			return b, err
		}
		if isNoRows(err) || (actor.Role != "owner" && actor.Role != "admin") {
			return b, forbidden("Права администратора не подтверждены")
		}
		return b, nil
	}
	m, err := q.GetDistributionMappingByCRM(ctx, db.GetDistributionMappingByCRMParams{CompanyID: b.CompanyID, BindingID: b.ID, CrmUserID: in.UserID})
	if err != nil && !isNoRows(err) {
		return b, err
	}
	if isNoRows(err) || !m.UserID.Valid || m.State != "verified" || m.UserStatus != "active" || (m.UserRole != "admin" && m.UserRole != "owner") {
		return b, forbidden("Управление распределением недоступно")
	}
	return b, nil
}

func (s *Service) DistributionWidgetSetup(ctx context.Context, in WidgetSetupInput) (json.RawMessage, error) {
	if !in.CRMAdmin || !canonicalAmoEntryID(in.UserID) || !s.now().Before(in.PrincipalExpiresAt) || in.PrincipalExpiresAt.After(s.now().Add(15*time.Minute)) {
		return nil, forbidden("Права администратора не подтверждены")
	}
	ctx, cancel := context.WithDeadline(ctx, in.PrincipalExpiresAt)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	binding, err := widgetSetupBinding(ctx, q, in)
	if err != nil {
		return nil, err
	}
	count, err := q.WidgetSetupGroupCount(ctx, db.WidgetSetupGroupCountParams{CompanyID: in.CompanyID, BindingID: in.BindingID})
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := map[string]any{"checkedAt": now, "mappingSync": "pending", "mappedEmployeeCount": nil, "groupCount": count, "group": nil, "rule": nil}
	synced := binding.MappingRevision == binding.MappingAckRevision
	if synced {
		mapped, err := q.WidgetSetupMappedCount(ctx, db.WidgetSetupMappedCountParams{CompanyID: in.CompanyID, BindingID: in.BindingID})
		if err != nil {
			return nil, err
		}
		out["mappingSync"], out["mappedEmployeeCount"] = "confirmed", mapped
	}
	groupID := in.GroupID
	if in.RuleID != uuid.Nil {
		r, err := q.GetDistributionRule(ctx, db.GetDistributionRuleParams{CompanyID: in.CompanyID, ID: in.RuleID})
		if err != nil && !isNoRows(err) {
			return nil, err
		}
		if isNoRows(err) || r.BindingID != in.BindingID || r.BindingRevision != in.BindingRevision {
			return nil, notFound("Правило")
		}
		if groupID != uuid.Nil && groupID != r.GroupID {
			return nil, validation("Группа и правило не совпадают")
		}
		groupID = r.GroupID
		out["rule"] = map[string]any{"active": r.Active, "source": r.Source, "executionMode": r.ExecutionMode}
	}
	if groupID != uuid.Nil {
		g, err := q.GetDistributionGroup(ctx, db.GetDistributionGroupParams{CompanyID: in.CompanyID, ID: groupID})
		if isNoRows(err) {
			return nil, notFound("Группа")
		}
		if err != nil {
			return nil, err
		}
		other, err := q.DistributionWidgetGroupOtherBinding(ctx, db.DistributionWidgetGroupOtherBindingParams{CompanyID: in.CompanyID, GroupID: groupID, BindingID: in.BindingID})
		if err != nil {
			return nil, err
		}
		if other {
			return nil, notFound("Группа")
		}
		group, err := s.widgetGroupSetup(ctx, q, binding, g, now, synced)
		if err != nil {
			return nil, err
		}
		out["group"] = group
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

type setupIssue struct {
	Code       string     `json:"code"`
	EmployeeID *uuid.UUID `json:"employeeId,omitempty"`
}

func (s *Service) widgetGroupSetup(ctx context.Context, q *db.Queries, b db.DistributionBinding, g db.DistributionGroup, now time.Time, synced bool) (any, error) {
	disabled := make(map[uuid.UUID]bool, len(g.DisabledMemberIds))
	for _, id := range g.DisabledMemberIds {
		disabled[id] = true
	}
	enabled := 0
	for _, id := range g.MemberIds {
		if !disabled[id] {
			enabled++
		}
	}
	issues := []setupIssue{}
	out := map[string]any{"memberCount": len(g.MemberIds), "enabledCount": enabled, "availableNowCount": nil, "configuredCount": nil, "nextShiftAt": nil}
	if !synced {
		out["issues"] = []setupIssue{{Code: "mapping_pending"}}
		return out, nil
	}
	if enabled == 0 {
		out["configuredCount"], out["availableNowCount"], out["issues"] = 0, 0, issues
		return out, nil
	}
	var refs *corebridge.References
	timezone := b.AccountTimezone.String
	if s.distributionCore != nil {
		r, err := s.distributionCore.References(ctx, bindingScope(b))
		if err == nil && validateDistributionReferences(r, now) == nil && r.FreshUntil.After(now) && !r.FetchedAt.After(now.Add(time.Minute)) {
			refs = &r
			if validAccountTimezone(r.Timezone) && !r.TimezoneFetchedAt.IsZero() && !r.TimezoneFetchedAt.After(now.Add(time.Minute)) {
				timezone = r.Timezone
			}
		}
	}
	if refs == nil {
		out["issues"] = []setupIssue{{Code: "crm_users_unavailable"}}
		return out, nil
	}
	rows, _, err := s.distributionAvailability(ctx, q, b, g, timezone, now, refs)
	if err != nil {
		return nil, err
	}
	configured, available := 0, 0
	var next *time.Time
	for _, a := range rows {
		if disabled[a.EmployeeID] {
			continue
		}
		switch a.Reason {
		case "available", "outside_shift", "off", "vacation", "sick", "trip", "shift_not_found_within_horizon":
			configured++
			if a.Available {
				available++
			}
			if a.NextShift != nil && (next == nil || a.NextShift.Before(*next)) {
				next = a.NextShift
			}
		default:
			id := a.EmployeeID
			issues = append(issues, setupIssue{a.Reason, &id})
		}
	}
	out["configuredCount"], out["availableNowCount"], out["nextShiftAt"], out["issues"] = configured, available, next, issues
	return out, nil
}
