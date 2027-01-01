CREATE TABLE turn (
  id             INTEGER PRIMARY KEY,
  at_ms          INTEGER NOT NULL,
  at_utc         TEXT GENERATED ALWAYS AS (
                   strftime('%Y-%m-%dT%H:%M:%fZ', at_ms/1000.0, 'unixepoch')
                 ) VIRTUAL,
  protocol       TEXT NOT NULL CHECK (octet_length(protocol) BETWEEN 1 AND 64),
  format_version INTEGER NOT NULL DEFAULT 1 CHECK (format_version >= 1),
  transport      TEXT NOT NULL CHECK (transport IN ('buffered','sse','websocket')),
  request_id     TEXT NOT NULL,
  completion_id  TEXT NOT NULL,
  turn_index     INTEGER NOT NULL,
  model          TEXT NOT NULL,
  requested_model TEXT,
  native_usage   TEXT NOT NULL CHECK (octet_length(native_usage) BETWEEN 2 AND 1024
                   AND json_valid(native_usage, 1) AND json_type(native_usage) = 'object'),
  evidence       TEXT CHECK (evidence IS NULL OR
                   (json_valid(evidence, 1) AND json_type(evidence) = 'object'))
) STRICT;
