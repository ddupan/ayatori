-- +goose Up
ALTER TABLE load_balancers ADD COLUMN status jsonb NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE load_balancers DROP COLUMN status;
