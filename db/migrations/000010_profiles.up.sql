-- Signed DP-1 Profiles (core v1.2.0 profile.md, dp1#68), one row per subject.
--
-- A Profile has no id, slug or created: its identity is entity.key, a DID. subject_key is that DID in
-- the feed's normal form (executor.NormalizeProfileKey: the address of a did:pkh:eip155 DID lower-cased,
-- everything else as written), so GET /api/v1/profiles/{key} finds one row whichever case the address
-- was written in.
--
-- body is BYTEA, not JSONB like the document tables. Nothing in the feed reads into a profile (no
-- membership, no item index, no filters), so there is no reason to pay jsonb's rewrite: the bytes a
-- client PUT are the bytes GET serves, which keeps the strong ETag equal to a hash of what the signer
-- produced. TEXT would refuse a body carrying invalid UTF-8 inside a string with a 500.
--
-- signer_trust and signer_kid record why the row was accepted: 'subject' when the subject's own key
-- signed it, 'publisher' when an operator-allowlisted publisher did (profile.md §4.3). A publisher-signed
-- row never replaces a subject-signed one (executor.PutProfile).
--
-- No tombstone table: profiles have no DELETE (withdrawal is out of scope in profile.md §1.2).
CREATE TABLE IF NOT EXISTS profiles (
    subject_key  TEXT        PRIMARY KEY,
    signer_trust TEXT        NOT NULL CHECK (signer_trust IN ('subject', 'publisher')),
    signer_kid   TEXT        NOT NULL,
    body         BYTEA       NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- updated_at is the conditional-write token, as on the document tables (000008): strictly increasing.
DROP TRIGGER IF EXISTS tr_profiles_updated_at ON profiles;
CREATE TRIGGER tr_profiles_updated_at
    BEFORE INSERT OR UPDATE ON profiles
    FOR EACH ROW
    EXECUTE FUNCTION dp1_feed_set_updated_at();
