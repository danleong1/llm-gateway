CREATE TABLE teams (
    id                    text PRIMARY KEY,
    name                  text NOT NULL DEFAULT '',
    rpm_limit             integer NOT NULL DEFAULT 0 CHECK (rpm_limit >= 0),
    tpm_limit             integer NOT NULL DEFAULT 0 CHECK (tpm_limit >= 0),
    monthly_budget_micros bigint NOT NULL DEFAULT 0 CHECK (monthly_budget_micros >= 0),
    soft_limit_pct        integer NOT NULL DEFAULT 0 CHECK (soft_limit_pct BETWEEN 0 AND 100),
    log_prompts           boolean NOT NULL DEFAULT false,
    created_at            timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
    id             text PRIMARY KEY,
    team_id        text NOT NULL REFERENCES teams (id),
    key_hash       text NOT NULL UNIQUE CHECK (key_hash LIKE 'sha256:%'),
    prefix         text NOT NULL DEFAULT '',
    name           text NOT NULL DEFAULT '',
    rpm_limit      integer NOT NULL DEFAULT 0 CHECK (rpm_limit >= 0),
    tpm_limit      integer NOT NULL DEFAULT 0 CHECK (tpm_limit >= 0),
    allowed_models text[] NOT NULL DEFAULT '{}',
    revoked_at     timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX api_keys_team_id_idx ON api_keys (team_id);

-- Append-only, so no foreign keys: a batch insert must never fail on one row.
CREATE TABLE usage (
    id                bigint GENERATED ALWAYS AS IDENTITY,
    request_id        text NOT NULL,
    team_id           text NOT NULL,
    key_id            text NOT NULL,
    logical_model     text NOT NULL,
    provider          text NOT NULL,
    model             text NOT NULL,
    prompt_tokens     integer NOT NULL,
    completion_tokens integer NOT NULL,
    cost_micros       bigint NOT NULL,
    status            smallint NOT NULL,
    attempts          smallint NOT NULL,
    ttft_ms           integer,
    latency_ms        integer NOT NULL,
    created_at        timestamptz NOT NULL,
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);

CREATE INDEX usage_team_id_created_at_idx ON usage (team_id, created_at);
