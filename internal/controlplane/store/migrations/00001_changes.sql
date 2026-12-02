-- +goose Up
-- 单行计数器：每个写事务先自增它取得自己的 revision。行锁持有到提交，写事务因此按它串行化，
-- revision 的分配顺序即提交顺序（ADR-0029「变更 broker 与 watch」）。compacted 之前的变更已删除。
CREATE TABLE revision (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    current bigint NOT NULL,
    compacted bigint NOT NULL
);
INSERT INTO revision VALUES (true, 0, 0);

CREATE TABLE changes (
    revision bigint NOT NULL,
    seq integer NOT NULL,
    kind text NOT NULL,
    key text NOT NULL,
    type text NOT NULL CHECK (type IN ('ADDED', 'MODIFIED', 'DELETED')),
    object jsonb NOT NULL,
    PRIMARY KEY (revision, seq)
);

-- +goose Down
DROP TABLE changes;
DROP TABLE revision;
