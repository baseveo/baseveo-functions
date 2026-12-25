-- What a function is. Only this service reads these tables: they belong to its own role, which
-- no other service can become.
CREATE TABLE baseveo_functions.functions (
    name text PRIMARY KEY CHECK (name ~ '^[a-z][a-z0-9-]{0,62}$'),
    -- No active version: a function that only has secrets yet.
    active_version integer,
    enabled boolean NOT NULL DEFAULT true,
    last_version integer NOT NULL DEFAULT 0,
    -- Changes with everything a process depends on: version, state and secrets.
    revision bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- One for all functions: a function deleted and made again never has a revision it already had.
CREATE SEQUENCE baseveo_functions.revisions;
ALTER TABLE baseveo_functions.functions
    ALTER COLUMN revision SET DEFAULT nextval('baseveo_functions.revisions');

-- A version never changes.
CREATE TABLE baseveo_functions.versions (
    function text NOT NULL REFERENCES baseveo_functions.functions (name) ON DELETE CASCADE,
    number integer NOT NULL,
    -- Of the settings, the code and the files: the same upload is the same version.
    digest bytea NOT NULL,
    settings jsonb NOT NULL,
    bundle bytea NOT NULL,
    typescript boolean NOT NULL,
    sources jsonb NOT NULL,
    assets jsonb NOT NULL,
    size integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (function, number),
    UNIQUE (function, digest)
);

ALTER TABLE baseveo_functions.functions
    ADD FOREIGN KEY (name, active_version) REFERENCES baseveo_functions.versions (function, number);

CREATE TABLE baseveo_functions.secrets (
    function text NOT NULL REFERENCES baseveo_functions.functions (name) ON DELETE CASCADE,
    name text NOT NULL,
    -- The key that encrypted it, from FUNCTIONS_ENCRYPTION_KEYS.
    key_id text NOT NULL,
    sealed bytea NOT NULL,
    -- To see whether two values are the same without knowing them. Made with the key.
    fingerprint text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (function, name)
);

-- The calls nobody waits for, before and after they run, and the calls worth a look: those that
-- failed or wrote something.
CREATE TABLE baseveo_functions.executions (
    id text PRIMARY KEY,
    function text NOT NULL REFERENCES baseveo_functions.functions (name) ON DELETE CASCADE,
    trigger text NOT NULL CHECK (trigger IN ('request', 'async', 'schedule', 'event')),
    status text NOT NULL CHECK (status IN ('queued', 'running', 'succeeded', 'failed')),
    -- When it may start.
    run_at timestamptz NOT NULL DEFAULT now(),
    -- An asynchronous call as it came, with the credentials of its caller: encrypted, and removed
    -- when it starts.
    key_id text,
    sealed bytea,
    -- What an event or a schedule says. It holds no credential.
    payload jsonb,
    -- One call for each minute of each schedule, whatever the number of instances.
    schedule text,
    user_id text,
    request_id text,
    -- A call still running after this lost its instance.
    lease_until timestamptz,
    version integer,
    failure text,
    response_status integer,
    cold boolean,
    waited_ms double precision,
    duration_ms double precision,
    cpu_ms double precision,
    memory_bytes bigint,
    output text,
    created_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    finished_at timestamptz
);

CREATE INDEX executions_queue ON baseveo_functions.executions (run_at, id) WHERE status = 'queued';
CREATE INDEX executions_running ON baseveo_functions.executions (lease_until) WHERE status = 'running';
CREATE INDEX executions_by_function ON baseveo_functions.executions (function, created_at DESC, id DESC);
CREATE INDEX executions_by_age ON baseveo_functions.executions (finished_at) WHERE finished_at IS NOT NULL;
CREATE UNIQUE INDEX executions_by_schedule ON baseveo_functions.executions (function, schedule, run_at) WHERE trigger = 'schedule';

-- Asks for a call of a function from SQL, in the transaction of the caller: nothing is called when
-- it is rolled back, and nothing is lost once it is committed.
CREATE FUNCTION baseveo_functions.call(function_name text, body jsonb DEFAULT '{}', run_at timestamptz DEFAULT now())
    RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    execution text := replace(gen_random_uuid()::text, '-', '');
BEGIN
    IF NOT EXISTS (SELECT FROM baseveo_functions.functions WHERE name = function_name) THEN
        RAISE EXCEPTION 'function "%" does not exist', function_name USING ERRCODE = 'undefined_object';
    END IF;
    INSERT INTO baseveo_functions.executions (id, function, trigger, status, run_at, payload)
    VALUES (execution, function_name, 'event', 'queued', run_at, body);
    RETURN execution;
END
$$;

-- For CREATE TRIGGER ... EXECUTE FUNCTION baseveo_functions.call_on_change('name').
CREATE FUNCTION baseveo_functions.call_on_change()
    RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    IF TG_NARGS <> 1 THEN
        RAISE EXCEPTION 'call_on_change needs the name of a function';
    END IF;
    -- What a BEFORE trigger returns decides whether the row is written.
    IF TG_WHEN <> 'AFTER' THEN
        RAISE EXCEPTION 'call_on_change is for AFTER triggers';
    END IF;
    -- A write of the project must not fail because a function was deleted.
    IF NOT EXISTS (SELECT FROM baseveo_functions.functions WHERE name = TG_ARGV[0]) THEN
        RAISE WARNING 'trigger % calls the function "%", which does not exist', TG_NAME, TG_ARGV[0];
        RETURN NULL;
    END IF;
    INSERT INTO baseveo_functions.executions (id, function, trigger, status, payload)
    VALUES (replace(gen_random_uuid()::text, '-', ''), TG_ARGV[0], 'event', 'queued', jsonb_build_object(
        'type', TG_OP, 'schema', TG_TABLE_SCHEMA, 'table', TG_TABLE_NAME,
        'record', CASE WHEN TG_OP IN ('INSERT', 'UPDATE') AND TG_LEVEL = 'ROW' THEN to_jsonb(NEW) END,
        'old_record', CASE WHEN TG_OP IN ('UPDATE', 'DELETE') AND TG_LEVEL = 'ROW' THEN to_jsonb(OLD) END));
    RETURN NULL;
END
$$;

REVOKE ALL ON FUNCTION baseveo_functions.call(text, jsonb, timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION baseveo_functions.call_on_change() FROM PUBLIC;
-- The role of the project's own migrations. Requests cannot call them; a function of the project
-- with SECURITY DEFINER can, for whom it chooses.
DO $$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'baseveo_api') THEN
        GRANT USAGE ON SCHEMA baseveo_functions TO baseveo_api;
        GRANT EXECUTE ON FUNCTION baseveo_functions.call(text, jsonb, timestamptz) TO baseveo_api;
        GRANT EXECUTE ON FUNCTION baseveo_functions.call_on_change() TO baseveo_api;
    END IF;
END
$$;
