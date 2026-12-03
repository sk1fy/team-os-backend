//go:build integration

package application

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sk1fy/team-os-backend/services/company/internal/corebridge"
)

type delayedSetupDirectory struct{ DistributionCore }

func (delayedSetupDirectory) SetupReferences(ctx context.Context, _ corebridge.Scope) (corebridge.SetupReferences, error) {
	<-ctx.Done()
	return corebridge.SetupReferences{}, ctx.Err()
}

func TestWidgetScheduleSharedCalendarAndSetup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	pool := companyAccessTestPool(t, ctx)
	now := time.Now().UTC()
	svc := companyRegistrationTestService(t, pool, &companyRegistrationTestClock{value: now})
	svc.amoEntrySubjectChecker = amoEntryCheckerFunc(func(context.Context, AmoEntrySubject) (bool, error) { return true, nil })
	account := fmt.Sprint(now.UnixNano())
	own := entryTestInput(account, "100", "schedule-admin-"+account+"@example.test")
	owner, err := svc.ProvisionAmoWidgetEntry(ctx, own)
	if err != nil {
		t.Fatal(err)
	}
	who := entryTestInput(own.AccountID, "200", "schedule-staff-"+account+"@example.test")
	employee, err := svc.ProvisionAmoWidgetEntry(ctx, who)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE users SET role='employee' WHERE id=$1", employee.UserID)
	exec("INSERT INTO employee_section_access(company_id,user_id,section) VALUES ($1,$2,'schedule')", owner.CompanyID, employee.UserID)
	in := WidgetScheduleInput{AccountID: own.AccountID, CompanyID: owner.CompanyID, UserID: own.ActorID, InstallationID: uuid.New(), IntegrationID: uuid.New(), CRMAdmin: true, PrincipalExpiresAt: now.Add(5 * time.Minute), Timezone: "Europe/Moscow"}
	request := func(kind string, in WidgetScheduleInput) map[string]any {
		t.Helper()
		raw, err := svc.WidgetSchedule(ctx, kind, in)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err = json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	in.SigningKeyID = "schedule-fixture"
	readOnly := request("bootstrap", in)
	if readOnly["canManage"] != false || readOnly["canRead"] != true || readOnly["setup"] != nil {
		t.Fatalf("bootstrap without installation management grant: %v", readOnly)
	}
	if _, err := svc.WidgetSchedule(ctx, "candidates", in); !isCompanyError(err, ErrorForbidden) {
		t.Fatalf("candidate list without installation management grant: %v", err)
	}
	exec("INSERT INTO distribution_service_grants(key_id,company_id,installation_id,capability) VALUES ($1,$2,$3,'schedule-manage')", in.SigningKeyID, in.CompanyID, in.InstallationID)
	boot := request("bootstrap", in)
	if boot["canManage"] != true || boot["timezone"] != "Europe/Moscow" || boot["setup"].(map[string]any)["includedCount"] != float64(0) {
		t.Fatal(boot)
	}
	page := int32(1)
	in.Limit = &page
	if got := request("candidates", in); got["hasMore"] != true || len(got["items"].([]any)) != 1 {
		t.Fatal(got)
	}
	in.ID = owner.UserID
	in.Payload = json.RawMessage(`{"template":{"type":"week","days":[0,1,2,3,4,5,6],"start":"20:00","end":"08:00"}}`)
	if got := request("members", in); got["showInSchedule"] != true {
		t.Fatal(got)
	}
	own.Intent = "enter"
	if _, err = svc.ProvisionAmoWidgetEntry(ctx, own); err != nil {
		t.Fatal(err)
	}
	if got := request("bootstrap", in); len(got["employees"].([]any)) != 1 {
		t.Fatal("enter erased calendar", got)
	}
	in.Payload = json.RawMessage(`{"template":{"type":"week","days":[null],"start":"09:00","end":"17:00"}}`)
	if _, err := svc.WidgetSchedule(ctx, "templates", in); !isCompanyError(err, ErrorValidation) {
		t.Fatalf("invalid weekday accepted: %v", err)
	}
	in.Payload = json.RawMessage(`{"template":{"type":"cycle","on":2,"off":2,"cycleStart":"2026-12-01","start":"20:00","end":"08:00"}}`)
	// Two managers may update a calendar while the same employee is the actor and target.
	const writers = 8
	start := make(chan struct{})
	results := make(chan error, writers)
	for range writers {
		go func() {
			<-start
			_, err := svc.WidgetSchedule(ctx, "templates", in)
			results <- err
		}()
	}
	close(start)
	for range writers {
		if err := <-results; err != nil {
			t.Errorf("parallel template update: %v", err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	actor := Actor{CompanyID: owner.CompanyID, UserID: owner.UserID, Role: "owner"}
	schedules, err := svc.ListSchedules(ctx, actor)
	if err != nil || len(schedules) != 1 || schedules[0].Template.Type != "cycle" {
		t.Fatalf("%v %v", schedules, err)
	}
	day := now.Format(time.DateOnly)
	in.Month = now.Format("2006-01")
	batch := fmt.Sprintf(`[{"userId":"%s","date":"%s","type":"vacation"},{"userId":"%s","date":"%s","type":"off"}]`, owner.UserID, day, uuid.New(), day)
	in.Payload = json.RawMessage(batch)
	_, err = svc.WidgetSchedule(ctx, "exceptions", in)
	if !isCompanyError(err, ErrorNotFound) {
		t.Fatal(err)
	}
	if got := request("month", in); len(got["exceptions"].([]any)) != 0 {
		t.Fatal("partial write", got)
	}
	in.Payload = json.RawMessage(fmt.Sprintf(`[{"userId":"%s","date":"%s","type":"vacation"}]`, owner.UserID, day))
	for i := 0; i < 2; i++ {
		if _, err = svc.WidgetSchedule(ctx, "exceptions", in); err != nil {
			t.Fatal(err)
		}
	}
	if got := request("month", in); len(got["exceptions"].([]any)) != 1 {
		t.Fatal("duplicate date", got)
	}
	reader := in
	reader.UserID = who.ActorID
	if got := request("bootstrap", reader); got["canManage"] != false || got["setup"] != nil {
		t.Fatal(got)
	}
	for _, kind := range []string{"candidates", "members", "templates", "exceptions"} {
		if _, err = svc.WidgetSchedule(ctx, kind, reader); !isCompanyError(err, ErrorForbidden) {
			t.Fatal(kind, err)
		}
	}
	exec("DELETE FROM employee_section_access WHERE user_id=$1", employee.UserID)
	if _, err = svc.WidgetSchedule(ctx, "month", reader); !isCompanyError(err, ErrorForbidden) {
		t.Fatal(err)
	}

	core := &fakeDistributionCore{bindings: map[uuid.UUID]corebridge.Binding{}, revoked: map[uuid.UUID]bool{}}
	core.refs = corebridge.References{Users: []corebridge.User{{ID: own.ActorID, IsActive: true}}, Pipelines: []corebridge.Pipeline{}, State: "fresh", FetchedAt: now, FreshUntil: now.Add(time.Hour), Timezone: "UTC", TimezoneFetchedAt: now}
	svc.distributionCore = core
	b, err := svc.LinkDistributionConnection(ctx, actor, DistributionLinkInput{InstallationID: uuid.New(), IntegrationID: uuid.New(), IntentID: uuid.New(), AccountID: own.AccountID, WidgetToken: "test"})
	if err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO distribution_employee_mappings(id,company_id,binding_id,user_id,user_id_snapshot,crm_user_id,state,verified_at) VALUES($1,$2,$3,$4,$4,$5,'verified',now())", uuid.New(), owner.CompanyID, b.BindingID, owner.UserID, own.ActorID)
	exec("UPDATE distribution_bindings SET mapping_revision=1,mapping_ack_revision=1 WHERE id=$1", b.BindingID)
	g, err := svc.CreateDistributionGroup(ctx, actor, CreateDistributionGroupInput{Name: "Группа", MemberIDs: []uuid.UUID{owner.UserID}})
	if err != nil {
		t.Fatal(err)
	}
	check := WidgetSetupInput{Scope: corebridge.Scope{CompanyID: owner.CompanyID, InstallationID: b.InstallationID, IntegrationID: b.IntegrationID, BindingID: b.BindingID, BindingRevision: 1, AccountID: own.AccountID}, CRMAdmin: true, UserID: own.ActorID, PrincipalExpiresAt: in.PrincipalExpiresAt, GroupID: g.ID}
	setup := func() map[string]any {
		t.Helper()
		raw, err := svc.DistributionWidgetSetup(ctx, check)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err = json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := setup()
	group := got["group"].(map[string]any)
	if got["mappedEmployeeCount"] != float64(1) || group["configuredCount"] != float64(1) || group["availableNowCount"] != float64(0) {
		t.Fatal(got)
	}
	checkPartial := func(wantCodes ...string) {
		t.Helper()
		got := setup()
		group := got["group"].(map[string]any)
		if got["mappedEmployeeCount"] != float64(1) || group["memberCount"] != float64(1) || group["availableNowCount"] != nil || group["configuredCount"] != nil {
			t.Fatal(got)
		}
		reasons := group["issues"].([]any)
		if len(reasons) != len(wantCodes) {
			t.Fatal(reasons)
		}
		for i, code := range wantCodes {
			if reasons[i].(map[string]any)["code"] != code {
				t.Fatal(reasons)
			}
		}
	}
	core.refs.Timezone = ""
	checkPartial("timezone_required")
	core.refs.Timezone = "UTC"
	core.refs.Users = nil
	checkPartial("crm_users_unavailable")
	core.refs.State = "error"
	checkPartial("crm_users_unavailable", "timezone_required")
	svc.distributionCore = delayedSetupDirectory{core}
	lookupStarted := time.Now()
	checkPartial("crm_users_unavailable", "timezone_required")
	if elapsed := time.Since(lookupStarted); elapsed >= 9*time.Second {
		t.Fatalf("setup exceeded outer HTTP budget: %v", elapsed)
	}
	svc.distributionCore = core
	exec("UPDATE distribution_bindings SET mapping_revision=2 WHERE id=$1", b.BindingID)
	limited, err := svc.DistributionWidgetAccess(ctx, DistributionWidgetAccessInput{Scope: check.Scope, UserID: check.UserID})
	if err != nil || limited.Allowed || limited.CanManage || limited.EmployeeID != uuid.Nil || limited.Reason != "mapping_pending" {
		t.Fatalf("pending runtime access: %+v %v", limited, err)
	}
	runtime := DistributionWidgetRuntimeInput{Scope: check.Scope, PrincipalExpiresAt: check.PrincipalExpiresAt, UserID: check.UserID, Kind: "groups"}
	if _, err := svc.DistributionWidgetRuntime(ctx, runtime); !isCompanyError(err, ErrorForbidden) {
		t.Fatalf("runtime groups while mappings pending: %v", err)
	}
	if got := setup(); got["mappingSync"] != "pending" || got["mappedEmployeeCount"] != nil {
		t.Fatal(got)
	}
	check.UserID = who.ActorID
	if _, err = svc.DistributionWidgetSetup(ctx, check); !isCompanyError(err, ErrorForbidden) {
		t.Fatal(err)
	}
}
