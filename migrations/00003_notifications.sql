-- +goose Up
CREATE TABLE notifications (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id         bigint      NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    incident_id     bigint      NULL REFERENCES incidents (id) ON DELETE SET NULL,
    kind            text        NOT NULL CHECK (kind IN ('down', 'up', 'flapping_start', 'flapping_end')),
    message         text        NOT NULL CHECK (char_length(message) <= 4096),
    state           text        NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'failed')),
    attempts        integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at timestamptz NOT NULL,
    last_error      text        NULL CHECK (octet_length(last_error) <= 512),
    created_at      timestamptz NOT NULL,
    sent_at         timestamptz NULL
);
CREATE INDEX notifications_pending_idx    ON notifications (id) WHERE state = 'pending';
CREATE INDEX notifications_created_at_idx ON notifications (created_at) WHERE state <> 'pending';

-- +goose Down
DROP TABLE notifications;
