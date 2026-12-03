DO $$ BEGIN IF EXISTS (SELECT 1 FROM distribution_service_grants WHERE capability IN ('schedule-read','schedule-manage','widget-setup')) THEN
 RAISE EXCEPTION 'Revoke and remove schedule and setup grants before rollback'; END IF; END $$;
ALTER TABLE distribution_service_grants DROP CONSTRAINT distribution_service_grants_capability_check;
ALTER TABLE distribution_service_grants ADD CONSTRAINT distribution_service_grants_capability_check CHECK (capability IN ('widget-access','decision-validation','event-delivery','result-delivery','widget-runtime'));
