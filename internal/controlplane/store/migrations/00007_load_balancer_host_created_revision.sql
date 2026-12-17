-- +goose Up
-- 主机创建时的 revision：assignments 的 watch 不能从它之前开始（同名重建的主机是新的集合）。已有主机取最后写入的
-- revision，只会让更早的起点多一次重新 list。
ALTER TABLE load_balancer_hosts ADD COLUMN created_revision bigint;
UPDATE load_balancer_hosts SET created_revision = revision;
ALTER TABLE load_balancer_hosts ALTER COLUMN created_revision SET NOT NULL;

-- +goose Down
ALTER TABLE load_balancer_hosts DROP COLUMN created_revision;
