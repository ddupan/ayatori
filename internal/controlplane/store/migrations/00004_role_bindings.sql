-- +goose Up
-- scope 与授权引擎中的对象 id 相同（platform:ayatori、project:<p>、loadbalancer:<p>/<n>）。范围对象删除时在
-- 同一事务中删除它的绑定。
CREATE TABLE role_bindings (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    scope text NOT NULL,
    role text NOT NULL,
    subject text NOT NULL,
    revision bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT role_bindings_scope_role_subject_key UNIQUE (scope, role, subject)
);

-- +goose Down
DROP TABLE role_bindings;
