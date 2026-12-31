-- ActionJob + ActionLog (P3-01): the action engine's bookkeeping.
--
-- ActionJob mirrors ScrapeJob's claim shape on purpose (same FIFO per-account
-- claim via (account_id, status, scheduled_at)); the worker callback and the
-- dashboard treat both uniformly. ActionLog is the verdict source of truth;
-- ActionJob.status is only a projection of the latest attempt.

-- name: CreateActionJob :one
INSERT INTO action_job (type, target_id, account_id, worker_id, template_id, status, scheduled_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetActionJobByID :one
SELECT *
FROM action_job
WHERE id = $1;

-- name: ClaimNextActionJob :one
-- Atomic FIFO claim for one account: PENDING + scheduled_at <= now() ordered by
-- scheduled_at, bumped to RUNNING, and stamped with the claiming worker. The
-- worker id is written here (not at enqueue time) because a job is assigned to
-- whichever worker owns the account's queue at claim time.
UPDATE action_job
SET status     = 'RUNNING',
    started_at = now(),
    dispatched_at = NULL,
    attempts   = attempts + 1,
    worker_id  = $2
WHERE id = (
    SELECT aj.id
    FROM action_job AS aj
    WHERE aj.account_id = $1
      AND aj.status     = 'PENDING'
      AND aj.scheduled_at <= now()
      -- A job enqueued before the auth rule existed must not run as a
      -- logged-out account: the claim is the last gate before dispatch.
      AND EXISTS (
          SELECT 1 FROM account a
          WHERE a.id = aj.account_id AND a.auth_status = 'AUTHENTICATED'
      )
    ORDER BY aj.scheduled_at
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING *;

-- name: SweepStaleRunningJobs :execrows
-- An unsent claim can be retried for free. If dispatch may have reached
-- the worker, surface the unknown outcome without re-posting automatically.
UPDATE action_job
SET status       = CASE WHEN dispatched_at IS NULL THEN 'PENDING'::job_status
                        ELSE 'FAILED'::job_status END,
    scheduled_at = CASE WHEN dispatched_at IS NULL THEN now() ELSE scheduled_at END,
    attempts     = CASE WHEN dispatched_at IS NULL THEN attempts - 1 ELSE attempts END,
    finished_at  = CASE WHEN dispatched_at IS NULL THEN NULL ELSE now() END,
    error        = CASE WHEN dispatched_at IS NULL THEN NULL
                        ELSE 'Worker did not report a verdict; verify the action before retrying' END
WHERE status = 'RUNNING'
  AND COALESCE(dispatched_at, started_at) < now() - make_interval(mins => $1::int);

-- name: MarkActionJobDispatched :execrows
-- Persist the attempt and worker before handing an action to the transport.
UPDATE action_job
SET worker_id = sqlc.arg(worker_id),
    dispatched_at = now()
WHERE id = sqlc.arg(id)
  AND attempts = sqlc.arg(attempt)
  AND status = 'RUNNING'
  AND dispatched_at IS NULL;

-- name: RescheduleActionJobBeforeDispatch :one
-- Undo a claim only if the caller knows this attempt was never delivered.
UPDATE action_job
SET status        = 'PENDING',
    scheduled_at  = sqlc.arg(scheduled_at),
    started_at    = NULL,
    dispatched_at = NULL,
    finished_at   = NULL,
    attempts      = attempts - 1
WHERE id = sqlc.arg(id)
  AND attempts = sqlc.arg(attempt)
  AND status = 'RUNNING'
RETURNING *;

-- name: CompleteActionJob :one
-- Terminal transition for a pre-dispatch failure. Worker callbacks use
-- RecordActionAttempt to write the log and project their verdict together.
UPDATE action_job
SET status      = $2,
    finished_at = now(),
    error       = $3
WHERE id = $1
  AND status IN ('PENDING', 'RUNNING')
RETURNING *;

-- name: RescheduleActionJob :one
-- Set a queued job's schedule. The scheduler uses the attempt-guarded
-- mutations for claims and callbacks.
UPDATE action_job
SET status       = 'PENDING',
    scheduled_at = $2,
    finished_at  = NULL
WHERE id = $1
  AND status IN ('PENDING', 'RUNNING')
RETURNING *;

-- name: RequeueFailedActionJob :one
-- Manual operator retry keeps the attempt sequence unique for callbacks.
UPDATE action_job
SET status       = 'PENDING',
    scheduled_at = $2,
    started_at   = NULL,
    dispatched_at = NULL,
    finished_at  = NULL,
    worker_id    = NULL,
    error        = NULL
WHERE id = $1
  AND status = 'FAILED'
RETURNING *;

-- name: SetActionJobTemplate :exec
-- Records the pool variant a job's text came from. Written at dispatch, after
-- the composer picks: the job row is created before any text exists (an
-- operator body, or a variant drawn at dispatch time), so this cannot be an
-- INSERT-time field. action_log.template_id is written separately from the
-- worker's callback echo; this is the queue-side projection of the same fact.
UPDATE action_job
SET template_id = $2
WHERE id = $1;

-- name: SetPendingActionJobsScheduledAt :execrows
-- "Run pending now": pull every PENDING row forward to one instant. One
-- statement, not a paged LIMIT/OFFSET walk — the walk ordered by scheduled_at
-- and then rewrote scheduled_at, re-sorting the set it was walking, so the
-- second page re-read rows the first page had already moved and the rows behind
-- them were never reached. Terminal and RUNNING rows are untouched; a PENDING
-- row already at $1 is rewritten to the same value.
UPDATE action_job
SET scheduled_at = $1
WHERE status = 'PENDING';

-- name: CancelActionJob :one
-- Operator cancel (dashboard). Same guard as CompleteActionJob: only a job
-- that could still be claimed/completed is cancellable, so a replayed cancel
-- cannot overwrite a verdict the worker already wrote. A RUNNING job is
-- cancellable too: the update does not stop the worker mid-action, but it
-- stops the stale-running sweep from requeuing it. A verified callback
-- can still record the external action if this attempt was dispatched.
UPDATE action_job
SET status      = 'CANCELLED',
    finished_at = now(),
    error       = 'Cancelled by operator',
    dispatched_at = CASE WHEN status = 'RUNNING' THEN dispatched_at ELSE NULL END
WHERE id = $1
  AND status IN ('PENDING', 'RUNNING')
RETURNING *;

-- name: CancelPendingActionJobs :execrows
-- "Cancel pending": one statement over the whole queued set, mirroring
-- SetPendingActionJobsScheduledAt. RUNNING and terminal rows are untouched —
-- cancelling a job after its worker claimed it would not stop the action, and
-- the per-row cancel exists for the RUNNING case.
UPDATE action_job
SET status      = 'CANCELLED',
    finished_at = now(),
    error       = 'Cancelled by operator'
WHERE status = 'PENDING';

-- name: ListActionJobs :many
SELECT *
FROM action_job
ORDER BY created_at DESC, id DESC
LIMIT $1 OFFSET $2;

-- name: ListActionJobsByStatus :many
SELECT *
FROM action_job
WHERE status = $1
ORDER BY scheduled_at
LIMIT $2 OFFSET $3;

-- name: ListActionJobsByAccount :many
SELECT *
FROM action_job
WHERE account_id = $1
ORDER BY scheduled_at DESC
LIMIT $2 OFFSET $3;

-- name: ListCommentedAccountIDsByTargetURL :many
-- Accounts that already landed a comment on this target. A second comment from
-- the same account is a duplicate post, and nothing downstream prevents one, so
-- the form has to know this BEFORE it queues another batch.
SELECT DISTINCT aj.account_id::text
FROM action_job AS aj
JOIN target AS t ON t.id = aj.target_id
WHERE aj.type = 'ACTION_COMMENT'
  AND aj.status = 'SUCCESS'
  -- Query strings are noise: the enqueue path stores the URL the operator
  -- pasted (utm_* and all) while the dashboard may offer the canonical one.
  AND rtrim(split_part(t.external_id, '?', 1), '/')
    = rtrim(split_part(sqlc.arg(target_url)::text, '?', 1), '/');

-- name: UpsertActionLog :one
-- The upsert heart of the callback path. A worker first reports RUNNING (no
-- screenshot yet, no verdict) and later the terminal verdict on the SAME row:
-- UNIQUE (action_job_id, attempt) makes the pair one row.
-- screenshot_url and response_excerpt use COALESCE so a terminal callback that
-- omits them never erases what the RUNNING callback or an earlier attempt
-- captured; rendered_text is the commanded input and is always authoritative.
INSERT INTO action_log (
    action_job_id, attempt, status, verified, worker_id, template_id, rendered_text,
    response_excerpt, error_class, screenshot_url, duration_ms
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (action_job_id, attempt) DO UPDATE
SET status           = EXCLUDED.status,
    verified         = EXCLUDED.verified,
    worker_id        = COALESCE(EXCLUDED.worker_id, action_log.worker_id),
    template_id      = COALESCE(EXCLUDED.template_id, action_log.template_id),
    response_excerpt = COALESCE(EXCLUDED.response_excerpt, action_log.response_excerpt),
    error_class      = COALESCE(EXCLUDED.error_class, action_log.error_class),
    screenshot_url   = COALESCE(EXCLUDED.screenshot_url, action_log.screenshot_url),
    duration_ms      = EXCLUDED.duration_ms,
    ts               = now()
RETURNING *;

-- name: RecordActionAttempt :one
-- Serialize against cancel, claim, sweep and other callbacks on the job row.
-- The attempt log and its queue projection commit together. The log upsert
-- only accepts the first terminal result and never changes it back to RUNNING.
WITH candidate AS (
    SELECT j.id, j.status, j.worker_id
    FROM action_job j
    WHERE j.id = sqlc.arg(job_id)
      AND j.attempts = sqlc.arg(attempt)
      AND j.dispatched_at IS NOT NULL
      AND (j.status = 'RUNNING'
           OR (j.status = 'CANCELLED' AND sqlc.arg(attempt_status)::attempt_status <> 'RUNNING'))
    FOR UPDATE
), recorded AS (
    INSERT INTO action_log (
        action_job_id, attempt, status, verified, worker_id, template_id,
        rendered_text, response_excerpt, error_class, screenshot_url, duration_ms
    )
    SELECT candidate.id, sqlc.arg(attempt), sqlc.arg(attempt_status), sqlc.arg(verified),
           COALESCE(sqlc.narg(worker_id)::uuid, candidate.worker_id), sqlc.narg(template_id)::uuid,
           sqlc.arg(rendered_text)::text, sqlc.narg(response_excerpt)::text,
           sqlc.narg(error_class)::text, sqlc.narg(screenshot_url)::text, sqlc.arg(duration_ms)::int
    FROM candidate
    ON CONFLICT (action_job_id, attempt) DO UPDATE
    SET status           = EXCLUDED.status,
        verified         = EXCLUDED.verified,
        worker_id        = COALESCE(EXCLUDED.worker_id, action_log.worker_id),
        template_id      = COALESCE(EXCLUDED.template_id, action_log.template_id),
        rendered_text    = COALESCE(NULLIF(EXCLUDED.rendered_text, ''), action_log.rendered_text),
        response_excerpt = COALESCE(EXCLUDED.response_excerpt, action_log.response_excerpt),
        error_class      = EXCLUDED.error_class,
        screenshot_url   = COALESCE(EXCLUDED.screenshot_url, action_log.screenshot_url),
        duration_ms      = EXCLUDED.duration_ms,
        ts               = now()
    WHERE action_log.status = 'RUNNING' AND EXCLUDED.status <> 'RUNNING'
    RETURNING action_log.*
), projected AS (
    UPDATE action_job j
    SET status = sqlc.arg(job_status)::job_status,
        scheduled_at = COALESCE(sqlc.narg(retry_at)::timestamptz, j.scheduled_at),
        finished_at = CASE WHEN sqlc.arg(job_status)::job_status = 'PENDING' THEN NULL ELSE now() END,
        error = sqlc.narg(job_error)::text
    FROM candidate, recorded
    WHERE j.id = candidate.id AND recorded.status <> 'RUNNING'
      AND (candidate.status = 'RUNNING' OR (recorded.status = 'SUCCESS' AND recorded.verified))
)
SELECT EXISTS (SELECT 1 FROM recorded);

-- name: GetActionLog :one
-- The latest attempt of a job, by (job, attempt).
SELECT *
FROM action_log
WHERE action_job_id = $1 AND attempt = $2;

-- name: ListActionLogsByJob :many
-- Every attempt of a job, newest first: the dashboard drawer that debugs one
-- action (P4-02) reads this.
SELECT *
FROM action_log
WHERE action_job_id = $1
ORDER BY attempt DESC;

-- name: ListActionLogsByErrorClass :many
-- The failure-class view (P3-12): counts and samples per class come from here.
SELECT *
FROM action_log
WHERE error_class = $1
ORDER BY ts DESC
LIMIT $2 OFFSET $3;

-- name: LatestActionLogsByJobs :many
-- The newest attempt of each of a set of jobs in one round trip (P3-13): the
-- queue view shows live status (job) plus the verdict that explains it (log),
-- and this keeps a 50-row page at one query rather than one per row.
-- DISTINCT ON is the per-group max: one row per job, the highest attempt.
SELECT DISTINCT ON (action_job_id) *
FROM action_log
WHERE action_job_id = ANY($1::uuid[])
ORDER BY action_job_id, attempt DESC;
