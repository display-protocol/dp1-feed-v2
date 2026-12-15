-- Profiles addressed by identity (DP-1 profile.md v0.2.0; design 2026-12-15 §6, §9): one row per
-- (entity.id, signer), so several signers can each host their own Profile of one person.
--
-- id_norm is the profile's entity.id lower-cased (dp1-go profile.NormalizeID): a UUID, nothing else.
-- signer_kid is the kid whose signature made the row acceptable, in the feed's key form
-- (executor.NormalizeProfileKey, so one did:pkh:eip155 address in two spellings is one signer). Different
-- signers never overwrite each other; each (id, signer) is replaced only by a strictly newer "updated".
--
-- subject_key is the profile's entity.key when it has one (a self-signed profile always does), kept as a
-- plain indexed column: it is informational here and is not part of any key.
--
-- body is BYTEA for the reason given in 000010: the stored bytes are the bytes served.
--
-- The old `profiles` table (000010, one row per subject DID) is left in place and is read-only from now
-- on: GET /api/v1/profiles/{did} still serves its bodies byte for byte, because the 283 published
-- Profiles are referenced at those URLs. Nothing is deleted or altered there.
CREATE TABLE IF NOT EXISTS profiles_by_id (
    id_norm      TEXT        NOT NULL,
    signer_kid   TEXT        NOT NULL,
    signer_trust TEXT        NOT NULL CHECK (signer_trust IN ('subject', 'publisher')),
    subject_key  TEXT,
    body         BYTEA       NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (id_norm, signer_kid)
);

CREATE INDEX IF NOT EXISTS idx_profiles_by_id_subject_key ON profiles_by_id (subject_key) WHERE subject_key IS NOT NULL;

-- updated_at is the conditional-write token, strictly increasing (000008).
DROP TRIGGER IF EXISTS tr_profiles_by_id_updated_at ON profiles_by_id;
CREATE TRIGGER tr_profiles_by_id_updated_at
    BEFORE INSERT OR UPDATE ON profiles_by_id
    FOR EACH ROW
    EXECUTE FUNCTION dp1_feed_set_updated_at();

-- Backfill from the old table by each body's entity.id. A row is copied only when the body decodes and
-- its entity.id is a UUID; any other row stays reachable through the old route alone. Done row by row
-- in a block so one undecodable body (the column is BYTEA and may hold invalid UTF-8 inside a string)
-- skips that row instead of failing the migration. Two old rows naming one id under one signer keep the
-- later-updated one. created_at is carried over so "earliest stored" still means earliest.
DO $$
DECLARE
    r RECORD;
    doc JSONB;
    pid TEXT;
    kid TEXT;
BEGIN
    FOR r IN SELECT subject_key, signer_trust, signer_kid, body, created_at FROM profiles ORDER BY updated_at ASC LOOP
        BEGIN
            doc := convert_from(r.body, 'UTF8')::jsonb;
            pid := lower(doc #>> '{entity,id}');
        EXCEPTION WHEN OTHERS THEN
            CONTINUE;
        END;
        IF pid IS NULL OR pid !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN
            CONTINUE;
        END IF;
        kid := r.signer_kid;
        IF kid LIKE 'did:pkh:eip155:%' THEN
            kid := substring(kid from '^(.*:)') || lower(substring(kid from '[^:]*$'));
        END IF;
        INSERT INTO profiles_by_id (id_norm, signer_kid, signer_trust, subject_key, body, created_at)
        VALUES (pid, kid, r.signer_trust, doc #>> '{entity,key}', r.body, r.created_at)
        ON CONFLICT (id_norm, signer_kid) DO UPDATE
            SET signer_trust = EXCLUDED.signer_trust, subject_key = EXCLUDED.subject_key, body = EXCLUDED.body;
    END LOOP;
END $$;
