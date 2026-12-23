-- The old key cannot hold an item without an id or a repeated id. The index is derived from playlists.body,
-- so those rows are dropped from it (the documents are untouched); of repeats, the first position stays.
DELETE FROM playlist_item_index WHERE item_id IS NULL;
DELETE FROM playlist_item_index a USING playlist_item_index b
WHERE a.playlist_id = b.playlist_id AND a.item_id = b.item_id AND a.position > b.position;

ALTER TABLE playlist_item_index DROP CONSTRAINT IF EXISTS playlist_item_index_pkey;
ALTER TABLE playlist_item_index ALTER COLUMN item_id SET NOT NULL;
ALTER TABLE playlist_item_index ADD CONSTRAINT playlist_item_index_pkey PRIMARY KEY (playlist_id, item_id);

CREATE INDEX IF NOT EXISTS idx_playlist_item_index_playlist_position
    ON playlist_item_index (playlist_id ASC, position ASC);
CREATE INDEX IF NOT EXISTS idx_playlist_item_index_created_position_item
    ON playlist_item_index (playlist_created_at ASC, position ASC, item_id ASC);
DROP INDEX IF EXISTS idx_playlist_item_index_created_playlist_position;
