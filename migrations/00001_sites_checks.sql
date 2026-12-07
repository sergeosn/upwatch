-- +goose Up
CREATE TABLE sites (
    id                    bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name                  text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    url                   text        NOT NULL CHECK (char_length(url) <= 2048),
    interval_seconds      integer     NOT NULL CHECK (interval_seconds > 0),
    timeout_seconds       integer     NOT NULL CHECK (timeout_seconds > 0),
    enabled               boolean     NOT NULL DEFAULT true,
    status                text        NOT NULL DEFAULT 'unknown'
                                      CHECK (status IN ('unknown', 'up', 'down')),
    consecutive_failures  integer     NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    consecutive_successes integer     NOT NULL DEFAULT 0 CHECK (consecutive_successes >= 0),
    streak_started_at     timestamptz NULL,
    flapping              boolean     NOT NULL DEFAULT false,
    status_changed_at     timestamptz NULL,
    last_checked_at       timestamptz NULL,
    next_check_at         timestamptz NOT NULL,
    created_at            timestamptz NOT NULL,
    updated_at            timestamptz NOT NULL,
    CHECK (consecutive_failures = 0 OR consecutive_successes = 0)
);
CREATE UNIQUE INDEX sites_url_key    ON sites (url);
CREATE INDEX        sites_due_idx    ON sites (next_check_at) WHERE enabled;
CREATE INDEX        sites_status_idx ON sites (status);

CREATE TABLE checks (
    id               bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id          bigint      NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    checked_at       timestamptz NOT NULL,
    success          boolean     NOT NULL,
    status_code      smallint    NULL CHECK (status_code BETWEEN 100 AND 599),
    response_time_ms integer     NULL CHECK (response_time_ms >= 0),
    error_kind       text        NULL CHECK (error_kind IN ('timeout', 'dns', 'connection', 'tls',
                                   'http_status', 'too_many_redirects', 'blocked_address', 'other')),
    error            text        NULL CHECK (octet_length(error) <= 512),
    attempts         smallint    NOT NULL CHECK (attempts >= 1),
    CHECK (success = (error_kind IS NULL))
);
CREATE INDEX checks_site_time_idx  ON checks (site_id, checked_at DESC, id DESC);
CREATE INDEX checks_checked_at_idx ON checks (checked_at); -- retention

-- +goose Down
DROP TABLE checks;
DROP TABLE sites;
