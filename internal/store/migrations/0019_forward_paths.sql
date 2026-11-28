-- Paths on an app's domains that go to another app: a site served as files whose
-- /api/* and /adm* belong to a shared app (barja.com's pages from its folder,
-- barja.com/api/* and /adm* from the CMS that publishes it), so the site needs no
-- process of its own. Off for every existing app: forward_to 0 sends nothing.
ALTER TABLE apps ADD COLUMN forward_paths TEXT NOT NULL DEFAULT '';
ALTER TABLE apps ADD COLUMN forward_to INTEGER NOT NULL DEFAULT 0;
