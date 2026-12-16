-- Serves GET /api/v1/profiles?key=: the ids one key signed as itself, earliest stored first
-- (store ListProfileIDsBySubject). Index only; no row changes.
CREATE INDEX IF NOT EXISTS idx_profiles_by_id_subject_signer
    ON profiles_by_id (signer_kid, created_at, id_norm) WHERE signer_trust = 'subject';
