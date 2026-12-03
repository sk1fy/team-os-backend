ALTER TABLE distribution_service_grants DROP CONSTRAINT distribution_service_grants_capability_check;
ALTER TABLE distribution_service_grants ADD CONSTRAINT distribution_service_grants_capability_check CHECK (capability IN ('widget-access','decision-validation','event-delivery','result-delivery','widget-runtime','schedule-read','schedule-manage','widget-setup'));
