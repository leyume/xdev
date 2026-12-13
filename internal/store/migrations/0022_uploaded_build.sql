-- Whether the folder a git app serves holds a build CI uploaded, rather than one
-- made on this server. Starting such an app must not rebuild over it: CI has the
-- build settings (VITE_* and the like), this server usually does not.
ALTER TABLE apps ADD COLUMN uploaded_build INTEGER NOT NULL DEFAULT 0;

-- Apps already deployed that way: their latest successful deploy was an upload.
UPDATE apps SET uploaded_build = 1
 WHERE git_url != '' AND serve_mode = 'serve' AND root_dir != ''
   AND (SELECT d.trigger FROM deployments d
         WHERE d.app_id = apps.id AND d.status = 'ok'
         ORDER BY d.id DESC LIMIT 1) = 'push';
