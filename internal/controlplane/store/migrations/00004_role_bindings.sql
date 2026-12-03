-- +goose Up
-- project 为 NULL 是平台级绑定；target 为 NULL 是授予整个项目，否则是项目中的一个对象（<collection>/<name>）。
-- 范围对象删除时在同一事务中删除它的绑定。
CREATE TABLE role_bindings (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project text,
    target text,
    role text NOT NULL,
    subject text NOT NULL,
    revision bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT role_bindings_target_in_project CHECK (target IS NULL OR project IS NOT NULL)
);

CREATE UNIQUE INDEX role_bindings_scope_role_subject_key
    ON role_bindings (coalesce(project, ''), coalesce(target, ''), role, subject);

-- +goose Down
DROP TABLE role_bindings;
