ALTER TABLE action_job ADD COLUMN dispatched_at timestamptz;

-- Older schedulers had no separate dispatch marker. An in-flight job may
-- still have a worker callback on its way across the upgrade.
UPDATE action_job
SET dispatched_at = started_at
WHERE status = 'RUNNING';
