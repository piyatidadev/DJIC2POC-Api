DROP INDEX IF EXISTS media_file_thumb_todo_idx;
DROP INDEX IF EXISTS media_file_taken_idx;
ALTER TABLE media_file
    DROP COLUMN IF EXISTS taken_at,
    DROP COLUMN IF EXISTS thumb_tries,
    DROP COLUMN IF EXISTS kind,
    DROP COLUMN IF EXISTS lens;
