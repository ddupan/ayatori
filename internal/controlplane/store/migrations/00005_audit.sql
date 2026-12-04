-- +goose Up
-- 审计记录（ADR-0029「认证、授权与审计」）。project 为 NULL 是平台范围；touched 是写入的对象在范围内的路径，
-- 供按对象过滤。revision 与 changes 只在提交的写入上有。
CREATE TABLE audit_records (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    time timestamptz NOT NULL DEFAULT clock_timestamp(),
    project text,
    subject text NOT NULL,
    groups text[] NOT NULL DEFAULT '{}',
    operation text NOT NULL,
    target text NOT NULL,
    decision text NOT NULL CHECK (decision IN ('allowed', 'denied')),
    granted_by text CHECK (granted_by IN ('deploymentAdmin', 'roleBinding')),
    permission text,
    status integer,
    revision bigint,
    changes jsonb,
    touched text[] NOT NULL DEFAULT '{}'
);

CREATE INDEX audit_records_scope ON audit_records (coalesce(project, ''), id DESC);
CREATE INDEX audit_records_time ON audit_records (time);

-- +goose Down
DROP TABLE audit_records;
