-- Drops only the table 000011 added. The old `profiles` table was never modified, so nothing is lost
-- that the old route cannot serve; Profiles first stored through the id route are lost.
DROP TABLE IF EXISTS profiles_by_id;
