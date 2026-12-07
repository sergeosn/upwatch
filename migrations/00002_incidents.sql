-- +goose Up
CREATE TABLE incidents (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id      bigint      NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    started_at   timestamptz NOT NULL,
    resolved_at  timestamptz NULL,
    cause        text        NOT NULL CHECK (octet_length(cause) <= 600),
    close_reason text        NULL CHECK (close_reason IN ('recovered', 'paused')),
    CHECK ((resolved_at IS NULL) = (close_reason IS NULL)),
    CHECK (resolved_at IS NULL OR resolved_at >= started_at)
);
CREATE UNIQUE INDEX incidents_one_open_per_site ON incidents (site_id) WHERE resolved_at IS NULL;
CREATE INDEX        incidents_site_started_idx  ON incidents (site_id, started_at DESC, id DESC);
CREATE INDEX        incidents_site_resolved_idx ON incidents (site_id, resolved_at)
                                                WHERE close_reason = 'recovered';

-- +goose Down
DROP TABLE incidents;
