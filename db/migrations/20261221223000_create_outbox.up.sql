-- Messages for other services, written in the transaction of the action
-- that produces them, then published by a relay.
CREATE TABLE outbox (
    id            UUID        PRIMARY KEY, -- UUIDv7: follows the creation order
    topic         TEXT        NOT NULL,    -- routing key, e.g. audit.event
    payload       JSONB       NOT NULL,
    occurred_at   TIMESTAMPTZ NOT NULL,
    dispatched_at TIMESTAMPTZ,             -- taken by a relay, retried after a delay
    published_at  TIMESTAMPTZ              -- confirmed by the broker
);

-- The relay only reads messages not yet published.
CREATE INDEX outbox_unpublished_idx ON outbox (occurred_at) WHERE published_at IS NULL;