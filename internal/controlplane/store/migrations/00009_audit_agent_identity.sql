-- +goose Up
-- LB 主机由 agent 自行注册：允许的依据是调用方的 SPIFFE ID 符合部署方的模板（ADR-0029「LB 主机与 Agent」）。
ALTER TABLE audit_records DROP CONSTRAINT audit_records_granted_by_check;
ALTER TABLE audit_records ADD CONSTRAINT audit_records_granted_by_check
    CHECK (granted_by IN ('deploymentAdmin', 'roleBinding', 'agentIdentity'));

-- +goose Down
DELETE FROM audit_records WHERE granted_by = 'agentIdentity';
ALTER TABLE audit_records DROP CONSTRAINT audit_records_granted_by_check;
ALTER TABLE audit_records ADD CONSTRAINT audit_records_granted_by_check
    CHECK (granted_by IN ('deploymentAdmin', 'roleBinding'));
