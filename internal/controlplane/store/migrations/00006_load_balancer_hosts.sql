-- +goose Up
CREATE TABLE load_balancer_hosts (
    name text PRIMARY KEY,
    uid uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    revision bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    deletion_requested_at timestamptz,
    agent text NOT NULL CONSTRAINT load_balancer_hosts_agent_key UNIQUE,
    status jsonb NOT NULL DEFAULT '{}',
    -- 心跳不产生 revision 与变更：只是在线状态的依据。
    last_seen timestamptz
);

-- +goose Down
DROP TABLE load_balancer_hosts;
