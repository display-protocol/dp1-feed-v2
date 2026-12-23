-- Key the item index by (playlist_id, position): a place in the document.
--
-- DP-1 makes items[].id optional and does not require it to be unique, so the old key (playlist_id, item_id)
-- refused documents the spec allows: a missing id was rejected before signing, a repeated id failed the
-- insert. item_id is now only the lookup value of GET /api/v1/playlist-items/{id}, NULL when the item has
-- none. Existing rows satisfy the new key as they are (positions come from array order) and are unchanged.
ALTER TABLE playlist_item_index DROP CONSTRAINT IF EXISTS playlist_item_index_pkey;
ALTER TABLE playlist_item_index ALTER COLUMN item_id DROP NOT NULL;
ALTER TABLE playlist_item_index ADD CONSTRAINT playlist_item_index_pkey PRIMARY KEY (playlist_id, position);

-- The primary key now serves per-playlist order.
DROP INDEX IF EXISTS idx_playlist_item_index_playlist_position;

-- Keyset index of GET /api/v1/playlist-items. item_id can no longer break ties; (playlist_id, position) does.
CREATE INDEX IF NOT EXISTS idx_playlist_item_index_created_playlist_position
    ON playlist_item_index (playlist_created_at ASC, playlist_id ASC, position ASC);
DROP INDEX IF EXISTS idx_playlist_item_index_created_position_item;
