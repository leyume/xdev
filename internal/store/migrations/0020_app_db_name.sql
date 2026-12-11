-- The shared database an app uses when it is not its own: a binary API sharing
-- a Laravel app's data on xdev-db. '' = the app's own (SharedDBName), as before.
-- An app with db_name set has only a user of its own there; deleting it drops
-- that user, never the database, and the owner's delete keeps the database
-- while another app still names it.
ALTER TABLE apps ADD COLUMN db_name TEXT NOT NULL DEFAULT '';
