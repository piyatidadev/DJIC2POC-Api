-- 0007: what the photos page filters and sorts on, and thumbnail retries.
--
-- lens: from the DJI file name suffix (DJI_<time>_<n>_W.JPG → wide, _Z zoom,
--   _T thermal, _V visible, _S super resolution); NULL when unknown.
-- kind: photo or video, from the file extension.
-- taken_at: created_time from the drone, or the upload time when the file
--   had none; the photos page sorts and pages by (taken_at, id).
-- thumb_tries: failed thumbnail attempts; c2-server stops after 3.

ALTER TABLE media_file
    ADD COLUMN lens        text CHECK (lens IN ('wide', 'zoom', 'ir', 'visible', 'sr')),
    ADD COLUMN kind        text NOT NULL DEFAULT 'photo' CHECK (kind IN ('photo', 'video')),
    ADD COLUMN thumb_tries smallint NOT NULL DEFAULT 0,
    ADD COLUMN taken_at    timestamptz GENERATED ALWAYS AS (COALESCE(created_time, uploaded_at)) STORED;

UPDATE media_file SET
    lens = CASE upper(substring(name FROM '^DJI_[0-9]+_[0-9]+_([A-Za-z])(?:[_.]|$)'))
               WHEN 'W' THEN 'wide' WHEN 'Z' THEN 'zoom' WHEN 'T' THEN 'ir'
               WHEN 'V' THEN 'visible' WHEN 'S' THEN 'sr' END,
    kind = CASE WHEN name ~* '\.(mp4|mov)$' THEN 'video' ELSE 'photo' END;

CREATE INDEX media_file_taken_idx ON media_file (workspace_id, taken_at DESC, id DESC);
-- Rows still waiting for a thumbnail (picked up by the worker after a restart).
CREATE INDEX media_file_thumb_todo_idx ON media_file (uploaded_at)
    WHERE thumb_key IS NULL AND kind = 'photo' AND thumb_tries < 3;
