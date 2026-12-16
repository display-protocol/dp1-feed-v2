-- Curator keys that have signed a playlist and therefore can no longer be removed from it.
--
-- A replace stores only the signatures of the latest submission, and any one declared curator may
-- replace alone. Without this column an owner who signed an earlier version would look like a key
-- that never signed, and a co-curator could remove it after one solo edit.
--
-- No backfill: the signers of the currently stored document are read from its signatures[] at
-- authorization time, and the first replace records them here. Signatures of versions overwritten
-- before this migration are not recoverable.
ALTER TABLE playlists ADD COLUMN IF NOT EXISTS signed_curators TEXT[] NOT NULL DEFAULT '{}';
