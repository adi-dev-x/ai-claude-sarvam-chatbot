-- Calls booked with an agent: at scheduled_at the agent's WebCall account calls the user.
-- Applied on every start (idempotent).

CREATE TABLE IF NOT EXISTS appointments (
    id           BIGSERIAL   PRIMARY KEY,
    -- the app (agent) that makes the call, e.g. irrl or bamboo
    agent        TEXT        NOT NULL,
    -- the WebCall user to call, and their name when booked
    user_id      BIGINT      NOT NULL,
    user_name    TEXT        NOT NULL DEFAULT '',
    -- what the user wants to talk about, in English; the call opens with it
    reason       TEXT        NOT NULL DEFAULT '',
    scheduled_at TIMESTAMPTZ NOT NULL,
    -- scheduled -> calling -> completed
    -- calling -> scheduled (retry) | missed | declined | failed;  scheduled -> cancelled
    status       TEXT        NOT NULL DEFAULT 'scheduled'
                 CHECK (status IN ('scheduled', 'calling', 'completed', 'missed', 'declined', 'failed', 'cancelled')),
    attempts     INT         NOT NULL DEFAULT 0,
    last_error   TEXT        NOT NULL DEFAULT '',
    -- the WebCall call id of the latest attempt
    call_id      TEXT        NOT NULL DEFAULT '',
    -- who booked it: an agent (e.g. central) or "api"
    booked_by    TEXT        NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    answered_at  TIMESTAMPTZ,
    ended_at     TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS appointments_due_idx  ON appointments (scheduled_at) WHERE status = 'scheduled';
CREATE INDEX IF NOT EXISTS appointments_user_idx ON appointments (user_id, scheduled_at DESC);
