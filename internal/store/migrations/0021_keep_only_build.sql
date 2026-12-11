-- A git app that serves a folder can keep only that folder between deploys:
-- after each build everything else in the checkout (sources, node_modules) is
-- deleted, .git and .env excepted. Off for every existing app.
ALTER TABLE apps ADD COLUMN keep_only_build INTEGER NOT NULL DEFAULT 0;
