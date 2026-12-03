-- +goose Up
CREATE TABLE projects (
    name text PRIMARY KEY,
    uid uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    revision bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE backends (
    project text NOT NULL REFERENCES projects (name),
    name text NOT NULL,
    uid uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    revision bigint NOT NULL,
    generation bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    spec jsonb NOT NULL,
    PRIMARY KEY (project, name)
);

CREATE TABLE load_balancers (
    project text NOT NULL REFERENCES projects (name),
    name text NOT NULL,
    uid uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    revision bigint NOT NULL,
    generation bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    deletion_requested_at timestamptz,
    spec jsonb NOT NULL,
    address inet NOT NULL CONSTRAINT load_balancers_address_key UNIQUE,
    PRIMARY KEY (project, name)
);

-- +goose Down
DROP TABLE load_balancers;
DROP TABLE backends;
DROP TABLE projects;
