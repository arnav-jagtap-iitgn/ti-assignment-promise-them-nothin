-- RelayAPI rate limiter schema (M3).
--
-- Two tables with distinct jobs:
--
--   request_log  is the COUNTING STATE. One row per ADMITTED request. This is
--                the sliding window log itself. Rejected requests never appear
--                here -- that is what makes a 429 free of charge, which matters
--                enormously for a client that retries aggressively.
--
--   decisions    is the AUDIT TRAIL. One row per decision, admitted or not,
--                carrying both the contracted and the effective limit. Written
--                in the same transaction as the counter update, so an admitted
--                request cannot exist without its audit record.

BEGIN;

-- ---------------------------------------------------------------------------
-- Counting state
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS request_log (
    id          bigserial   PRIMARY KEY,
    customer_id text        NOT NULL,
    -- Always written from the DATABASE clock (now()), never from an app node's
    -- clock. Three nodes must not be able to disagree about what time it is.
    admitted_at timestamptz NOT NULL
);

-- Every count and every cleanup filters on (customer_id, admitted_at). Without
-- this index both degrade to a sequential scan as the table grows, and the
-- limiter's latency becomes a function of total traffic rather than of one
-- customer's window.
CREATE INDEX IF NOT EXISTS request_log_customer_time_idx
    ON request_log (customer_id, admitted_at);

-- ---------------------------------------------------------------------------
-- Audit trail
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS decisions (
    id               bigserial   PRIMARY KEY,
    customer_id      text        NOT NULL,
    decided_at       timestamptz NOT NULL,
    admitted         boolean     NOT NULL,

    -- Both limits on every row. This is what lets us answer an enterprise
    -- security review honestly: the counting method is identical for everyone,
    -- and where the enforced number differs from the contracted one, the row
    -- says so and says why.
    contracted_limit integer     NOT NULL,
    effective_limit  integer     NOT NULL,
    override_active  boolean     NOT NULL,
    explanation      text        NOT NULL,

    -- Count of requests already in the trailing window at decision time. This
    -- is the number the admit/reject comparison was made against.
    window_count     integer     NOT NULL,
    window_seconds   integer     NOT NULL,

    node_id          text        NOT NULL
);

CREATE INDEX IF NOT EXISTS decisions_customer_time_idx
    ON decisions (customer_id, decided_at);

COMMIT;
