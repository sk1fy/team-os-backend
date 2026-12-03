-- name: WidgetScheduleActor :one
SELECT u.id, u.role,
       ARRAY(SELECT a.section FROM employee_section_access a WHERE a.company_id=u.company_id AND a.user_id=u.id)::text[] AS section_access
FROM company_integrations i
JOIN companies c ON c.id=i.company_id
JOIN user_external_identities x ON x.integration_id=i.id AND x.company_id=c.id AND x.provider=i.provider AND x.external_account_id=i.external_account_id
JOIN users u ON u.id=x.user_id AND u.company_id=c.id
WHERE c.id=sqlc.arg(company_id) AND c.status='active'
  AND (c.amo_account_id IS NULL OR c.amo_account_id=i.external_account_id)
  AND i.provider='rakurs' AND i.status='active' AND i.external_account_id=sqlc.arg(account_id)
  AND x.external_user_id=sqlc.arg(actor_id) AND x.status='active'
  AND u.status='active' AND u.external_deleted_at IS NULL
FOR SHARE OF c,i,x,u;

-- name: WidgetScheduleStaff :many
SELECT u.id, concat_ws(' ', u.first_name, u.last_name)::text AS name, u.show_in_schedule,
       s.template
FROM users u LEFT JOIN user_schedules s ON s.company_id=u.company_id AND s.user_id=u.id
WHERE u.company_id=$1 AND u.role IN ('owner','admin','employee') AND u.status='active' AND u.external_deleted_at IS NULL
ORDER BY name,u.id;

-- name: WidgetScheduleCandidates :many
SELECT u.id, concat_ws(' ', u.first_name, u.last_name)::text AS name, s.template
FROM users u LEFT JOIN user_schedules s ON s.company_id=u.company_id AND s.user_id=u.id
WHERE u.company_id=$1 AND u.role IN ('owner','admin','employee') AND u.status='active' AND u.external_deleted_at IS NULL AND NOT u.show_in_schedule
ORDER BY name,u.id LIMIT $2 OFFSET $3;

-- name: WidgetSetupGroupCount :one
SELECT count(*) FROM distribution_groups g
WHERE g.company_id=sqlc.arg(company_id) AND NOT EXISTS
    (SELECT 1 FROM distribution_rules r WHERE r.company_id=g.company_id AND r.group_id=g.id AND r.binding_id<>sqlc.arg(binding_id));

-- name: WidgetSetupMappedCount :one
SELECT count(*) FROM distribution_employee_mappings m JOIN users u ON u.id=m.user_id AND u.company_id=m.company_id
WHERE m.company_id=sqlc.arg(company_id) AND m.binding_id=sqlc.arg(binding_id) AND m.state='verified'
  AND u.status='active' AND u.external_deleted_at IS NULL;

-- name: LockWidgetScheduleManageGrant :one
SELECT active FROM distribution_service_grants
WHERE key_id=$1 AND company_id=$2 AND installation_id=$3 AND capability='schedule-manage'
FOR SHARE;
