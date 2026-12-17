-- +goose Up
-- 原生 API 没有 API group，Backend 改称 LoadBalancerBackend（同 LoadBalancerHost）。变更日志中的 kind 一并改写，
-- 从改名前的 revision watch 时收到的也是新 kind；审计记录是当时的事实，不改写。
ALTER TABLE backends RENAME TO load_balancer_backends;
ALTER TABLE load_balancer_backends RENAME CONSTRAINT backends_pkey TO load_balancer_backends_pkey;
ALTER TABLE load_balancer_backends RENAME CONSTRAINT backends_uid_key TO load_balancer_backends_uid_key;
ALTER TABLE load_balancer_backends RENAME CONSTRAINT backends_project_fkey TO load_balancer_backends_project_fkey;
UPDATE changes SET kind = 'LoadBalancerBackend' WHERE kind = 'Backend';

-- +goose Down
UPDATE changes SET kind = 'Backend' WHERE kind = 'LoadBalancerBackend';
ALTER TABLE load_balancer_backends RENAME CONSTRAINT load_balancer_backends_project_fkey TO backends_project_fkey;
ALTER TABLE load_balancer_backends RENAME CONSTRAINT load_balancer_backends_uid_key TO backends_uid_key;
ALTER TABLE load_balancer_backends RENAME CONSTRAINT load_balancer_backends_pkey TO backends_pkey;
ALTER TABLE load_balancer_backends RENAME TO backends;
