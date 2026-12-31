-- to_jsonb converts a value with the cast from its type to json, when there is one. A cast that the
-- project made would run its code here, with the rights of this service on every function, version
-- and secret. baseveo-infra refuses new ones; this refuses those that were already there. The casts
-- of extensions belong to a superuser and keep working.
CREATE OR REPLACE FUNCTION baseveo_functions.call_on_change()
    RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    refused text;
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
    SELECT format_type(conversion.castsource, NULL) INTO refused
    FROM pg_cast AS conversion
    JOIN pg_proc AS code ON code.oid = conversion.castfunc
    JOIN pg_roles AS owner ON owner.oid = code.proowner
    WHERE conversion.casttarget IN ('json'::regtype, 'jsonb'::regtype) AND NOT owner.rolsuper
    LIMIT 1;
    IF refused IS NOT NULL THEN
        RAISE EXCEPTION 'call_on_change does not run with the project''s own cast from % to json', refused
            USING ERRCODE = 'insufficient_privilege',
                  HINT = 'Drop this cast, or call baseveo_functions.call from a trigger of the project.';
    END IF;
    INSERT INTO baseveo_functions.executions (id, function, trigger, status, payload)
    VALUES (replace(gen_random_uuid()::text, '-', ''), TG_ARGV[0], 'event', 'queued', jsonb_build_object(
        'type', TG_OP, 'schema', TG_TABLE_SCHEMA, 'table', TG_TABLE_NAME,
        'record', CASE WHEN TG_OP IN ('INSERT', 'UPDATE') AND TG_LEVEL = 'ROW' THEN to_jsonb(NEW) END,
        'old_record', CASE WHEN TG_OP IN ('UPDATE', 'DELETE') AND TG_LEVEL = 'ROW' THEN to_jsonb(OLD) END));
    RETURN NULL;
END
$$;

-- The rows of the project, in clear, of the calls that ended: nothing reads them again.
UPDATE baseveo_functions.executions SET payload = NULL WHERE finished_at IS NOT NULL AND payload IS NOT NULL;
