package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/ahdirmai/jg-smm/apps/api/internal/domain"
	"github.com/ahdirmai/jg-smm/apps/api/internal/port"
	"github.com/ahdirmai/jg-smm/apps/api/internal/repository/sqlcgen"
)

// ActionRepo implements port.ActionStore on top of the sqlc query handle. It
// covers the P3 action engine: the job queue (claimed FIFO per account by a
// worker) and the per-attempt verdict log that worker callbacks write.
type ActionRepo struct {
	q *sqlcgen.Queries
}

// NewActionRepo binds the repo to a sqlc query handle.
func NewActionRepo(q *sqlcgen.Queries) *ActionRepo { return &ActionRepo{q: q} }

var _ port.ActionStore = (*ActionRepo)(nil)

// ---------------------------------------------------------------------------
// action jobs
// ---------------------------------------------------------------------------

// CreateActionJob enqueues one action. status defaults to PENDING and
// scheduled_at to now; the caller only sets the latter to honour cooldown and
// rate-limit gates (P3-09/P3-10). The defaults live here rather than relying
// on the column DEFAULT because the INSERT passes status explicitly.
func (r *ActionRepo) CreateActionJob(ctx context.Context, j domain.ActionJob) (domain.ActionJob, error) {
	if j.Status == "" {
		j.Status = domain.JobStatusPending
	}
	if j.ScheduledAt.IsZero() {
		j.ScheduledAt = time.Now().UTC()
	}
	row, err := r.q.CreateActionJob(ctx, sqlcgen.CreateActionJobParams{
		Type:        jobTypeEnum(j.Type),
		TargetID:    uuidValue(j.TargetID),
		AccountID:   uuidValue(j.AccountID),
		WorkerID:    uuidValue(j.WorkerID),
		TemplateID:  uuidValue(j.TemplateID),
		Status:      jobStatusEnum(j.Status),
		ScheduledAt: tsPtr(&j.ScheduledAt),
	})
	if err != nil {
		return domain.ActionJob{}, fmt.Errorf("repository.action.CreateActionJob: %w", err)
	}
	return actionJobDomain(row), nil
}

// GetActionJob returns one queued action by id.
func (r *ActionRepo) GetActionJob(ctx context.Context, id string) (domain.ActionJob, error) {
	row, err := r.q.GetActionJobByID(ctx, uuidValue(id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ActionJob{}, domain.ErrNotFound
		}
		return domain.ActionJob{}, fmt.Errorf("repository.action.GetActionJob: %w", err)
	}
	return actionJobDomain(row), nil
}

// ClaimNextActionJob claims the oldest eligible action for one account and
// stamps the claiming worker. Returns ErrNotFound when nothing is claimable so
// the caller's poll loop can idle instead of guessing.
func (r *ActionRepo) ClaimNextActionJob(ctx context.Context, accountID, workerID string) (domain.ActionJob, error) {
	row, err := r.q.ClaimNextActionJob(ctx, sqlcgen.ClaimNextActionJobParams{
		AccountID: uuidValue(accountID),
		WorkerID:  uuidValue(workerID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ActionJob{}, domain.ErrNotFound
		}
		return domain.ActionJob{}, fmt.Errorf("repository.action.ClaimNextActionJob: %w", err)
	}
	return actionJobDomain(row), nil
}

// CompleteActionJob projects a terminal verdict onto the job row so the queue
// can be listed without joining the log. The ActionLog row is the source of
// truth; this is the projection.
func (r *ActionRepo) CompleteActionJob(ctx context.Context, id string, status domain.JobStatus, errMsg *string) (domain.ActionJob, error) {
	row, err := r.q.CompleteActionJob(ctx, sqlcgen.CompleteActionJobParams{
		ID:     uuidValue(id),
		Status: jobStatusEnum(status),
		Error:  errMsg,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ActionJob{}, domain.ErrNotFound
		}
		return domain.ActionJob{}, fmt.Errorf("repository.action.CompleteActionJob: %w", err)
	}
	return actionJobDomain(row), nil
}

// SetActionJobTemplate records which pool variant produced a job's text. The
// scheduler calls it right after the composer picks, because the variant is not
// known when the job row is inserted. A failure is not fatal to the dispatch
// (the worker still echoes the id back and the log still records it).
func (r *ActionRepo) SetActionJobTemplate(ctx context.Context, id, templateID string) error {
	if err := r.q.SetActionJobTemplate(ctx, sqlcgen.SetActionJobTemplateParams{
		ID:         uuidValue(id),
		TemplateID: uuidValue(templateID),
	}); err != nil {
		return fmt.Errorf("repository.action.SetActionJobTemplate: %w", err)
	}
	return nil
}

func (r *ActionRepo) MarkActionJobDispatched(ctx context.Context, id string, attempt int, workerID string) error {
	n, err := r.q.MarkActionJobDispatched(ctx, sqlcgen.MarkActionJobDispatchedParams{
		ID:       uuidValue(id),
		Attempt:  int32(attempt),
		WorkerID: uuidValue(workerID),
	})
	if err != nil {
		return fmt.Errorf("repository.action.MarkActionJobDispatched: %w", err)
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *ActionRepo) RescheduleActionJobBeforeDispatch(ctx context.Context, id string, attempt int, scheduledAt time.Time) (domain.ActionJob, error) {
	row, err := r.q.RescheduleActionJobBeforeDispatch(ctx, sqlcgen.RescheduleActionJobBeforeDispatchParams{
		ID:          uuidValue(id),
		Attempt:     int32(attempt),
		ScheduledAt: tsPtr(&scheduledAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ActionJob{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.ActionJob{}, fmt.Errorf("repository.action.RescheduleActionJobBeforeDispatch: %w", err)
	}
	return actionJobDomain(row), nil
}

func (r *ActionRepo) RequeueFailedActionJob(ctx context.Context, id string, scheduledAt time.Time) (domain.ActionJob, error) {
	row, err := r.q.RequeueFailedActionJob(ctx, sqlcgen.RequeueFailedActionJobParams{
		ID:          uuidValue(id),
		ScheduledAt: tsPtr(&scheduledAt),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ActionJob{}, domain.ErrNotFound
		}
		return domain.ActionJob{}, fmt.Errorf("repository.action.RequeueFailedActionJob: %w", err)
	}
	return actionJobDomain(row), nil
}

// RescheduleActionJob returns a retryable job to the queue at a future time.
func (r *ActionRepo) RescheduleActionJob(ctx context.Context, id string, scheduledAt time.Time) (domain.ActionJob, error) {
	row, err := r.q.RescheduleActionJob(ctx, sqlcgen.RescheduleActionJobParams{
		ID:          uuidValue(id),
		ScheduledAt: tsPtr(&scheduledAt),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ActionJob{}, domain.ErrNotFound
		}
		return domain.ActionJob{}, fmt.Errorf("repository.action.RescheduleActionJob: %w", err)
	}
	return actionJobDomain(row), nil
}

// SetPendingActionJobsScheduledAt moves every PENDING job to one instant and
// reports the row count. The count is the whole answer the caller needs: a
// PENDING row cannot be moved twice, so RowsAffected is the number of distinct
// jobs that were pulled forward.
func (r *ActionRepo) SetPendingActionJobsScheduledAt(ctx context.Context, scheduledAt time.Time) (int64, error) {
	n, err := r.q.SetPendingActionJobsScheduledAt(ctx, tsPtr(&scheduledAt))
	if err != nil {
		return 0, fmt.Errorf("repository.action.SetPendingActionJobsScheduledAt: %w", err)
	}
	return n, nil
}

// CancelActionJob makes a queued or running job terminal. The SQL guard means
// an already-terminal row returns ErrNotFound rather than being overwritten;
// the service checks the status first so the caller gets a validation error.
func (r *ActionRepo) CancelActionJob(ctx context.Context, id string) (domain.ActionJob, error) {
	row, err := r.q.CancelActionJob(ctx, uuidValue(id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ActionJob{}, domain.ErrNotFound
		}
		return domain.ActionJob{}, fmt.Errorf("repository.action.CancelActionJob: %w", err)
	}
	return actionJobDomain(row), nil
}

// CancelPendingActionJobs cancels every PENDING row in one statement and
// reports the row count, same shape as SetPendingActionJobsScheduledAt.
func (r *ActionRepo) CancelPendingActionJobs(ctx context.Context) (int64, error) {
	n, err := r.q.CancelPendingActionJobs(ctx)
	if err != nil {
		return 0, fmt.Errorf("repository.action.CancelPendingActionJobs: %w", err)
	}
	return n, nil
}

// SweepStaleRunningJobs resolves dispatches whose worker never reported back.
func (r *ActionRepo) SweepStaleRunningJobs(ctx context.Context, staleAfter time.Duration) (int64, error) {
	mins := int(staleAfter / time.Minute)
	if mins < 1 {
		mins = 1
	}
	n, err := r.q.SweepStaleRunningJobs(ctx, int32(mins))
	if err != nil {
		return 0, fmt.Errorf("repository.action.SweepStaleRunningJobs: %w", err)
	}
	return n, nil
}

// ListActionJobs returns the newest actions first (the dashboard's queue view).
func (r *ActionRepo) ListActionJobs(ctx context.Context, limit, offset *int) ([]domain.ActionJob, error) {
	l, o := ptrPage(limit, offset)
	rows, err := r.q.ListActionJobs(ctx, sqlcgen.ListActionJobsParams{Limit: l, Offset: o})
	if err != nil {
		return nil, fmt.Errorf("repository.action.ListActionJobs: %w", err)
	}
	out := make([]domain.ActionJob, 0, len(rows))
	for _, row := range rows {
		out = append(out, actionJobDomain(row))
	}
	return out, nil
}

// ListActionJobsByStatus returns actions in one status (e.g. the PENDING queue
// depth, or the FAILED triage view).
func (r *ActionRepo) ListActionJobsByStatus(ctx context.Context, status domain.JobStatus, limit, offset *int) ([]domain.ActionJob, error) {
	l, o := ptrPage(limit, offset)
	rows, err := r.q.ListActionJobsByStatus(ctx, sqlcgen.ListActionJobsByStatusParams{
		Status: jobStatusEnum(status),
		Limit:  l,
		Offset: o,
	})
	if err != nil {
		return nil, fmt.Errorf("repository.action.ListActionJobsByStatus: %w", err)
	}
	out := make([]domain.ActionJob, 0, len(rows))
	for _, row := range rows {
		out = append(out, actionJobDomain(row))
	}
	return out, nil
}

// ListActionJobsByAccount returns one account's actions (the per-account
// queue/concurrency view).
func (r *ActionRepo) ListActionJobsByAccount(ctx context.Context, accountID string, limit, offset *int) ([]domain.ActionJob, error) {
	l, o := ptrPage(limit, offset)
	rows, err := r.q.ListActionJobsByAccount(ctx, sqlcgen.ListActionJobsByAccountParams{
		AccountID: uuidValue(accountID),
		Limit:     l,
		Offset:    o,
	})
	if err != nil {
		return nil, fmt.Errorf("repository.action.ListActionJobsByAccount: %w", err)
	}
	out := make([]domain.ActionJob, 0, len(rows))
	for _, row := range rows {
		out = append(out, actionJobDomain(row))
	}
	return out, nil
}

// ListCommentedAccountIDsByTargetURL answers "who already commented here" for
// the action form. Only SUCCESS rows count: a PENDING or FAILED attempt did not
// land a comment, and marking it would push the operator off the account that
// still needs one.
func (r *ActionRepo) ListCommentedAccountIDsByTargetURL(ctx context.Context, targetURL string) ([]string, error) {
	ids, err := r.q.ListCommentedAccountIDsByTargetURL(ctx, targetURL)
	if err != nil {
		return nil, fmt.Errorf("repository.action.ListCommentedAccountIDsByTargetURL: %w", err)
	}
	return ids, nil
}

// ---------------------------------------------------------------------------
// action logs
// ---------------------------------------------------------------------------

// UpsertActionLog writes one attempt's verdict. The (job, attempt) pair is the
// upsert key: the RUNNING report and the terminal verdict are one row, and the
// COALESCE in the query keeps an earlier screenshot/excerpt from being blanked
// by a callback that omits it.
func (r *ActionRepo) UpsertActionLog(ctx context.Context, l domain.ActionLog) (domain.ActionLog, error) {
	if l.Attempt <= 0 {
		// The CHECK constraint requires attempt > 0; the attempt number is the
		// retry counter, and attempt 0 has no meaning.
		return domain.ActionLog{}, fmt.Errorf("%w: attempt must be >= 1", domain.ErrValidation)
	}
	row, err := r.q.UpsertActionLog(ctx, sqlcgen.UpsertActionLogParams{
		ActionJobID:     uuidValue(l.ActionJobID),
		Attempt:         int32(l.Attempt),
		Status:          attemptStatusEnum(l.Status),
		Verified:        l.Verified,
		WorkerID:        uuidValue(l.WorkerID),
		TemplateID:      uuidValue(l.TemplateID),
		RenderedText:    l.RenderedText,
		ResponseExcerpt: textOrNull(l.ResponseExcerpt),
		ErrorClass:      textOrNull(l.ErrorClass),
		ScreenshotUrl:   textOrNull(l.ScreenshotURL),
		DurationMs:      int32(l.DurationMs),
	})
	if err != nil {
		return domain.ActionLog{}, fmt.Errorf("repository.action.UpsertActionLog: %w", err)
	}
	return actionLogDomain(row), nil
}

func (r *ActionRepo) RecordActionAttempt(ctx context.Context, l domain.ActionLog, status domain.JobStatus, retryAt *time.Time, jobError *string) error {
	recorded, err := r.q.RecordActionAttempt(ctx, sqlcgen.RecordActionAttemptParams{
		JobID:           uuidValue(l.ActionJobID),
		Attempt:         int32(l.Attempt),
		AttemptStatus:   attemptStatusEnum(l.Status),
		Verified:        l.Verified,
		WorkerID:        uuidValue(l.WorkerID),
		TemplateID:      uuidValue(l.TemplateID),
		RenderedText:    l.RenderedText,
		ResponseExcerpt: textOrNull(l.ResponseExcerpt),
		ErrorClass:      textOrNull(l.ErrorClass),
		ScreenshotUrl:   textOrNull(l.ScreenshotURL),
		DurationMs:      int32(l.DurationMs),
		JobStatus:       jobStatusEnum(status),
		RetryAt:         tsPtr(retryAt),
		JobError:        jobError,
	})
	if err != nil {
		return fmt.Errorf("repository.action.RecordActionAttempt: %w", err)
	}
	if !recorded {
		return domain.ErrNotFound
	}
	return nil
}

// GetActionLog returns one attempt of one job.
func (r *ActionRepo) GetActionLog(ctx context.Context, jobID string, attempt int) (domain.ActionLog, error) {
	row, err := r.q.GetActionLog(ctx, sqlcgen.GetActionLogParams{
		ActionJobID: uuidValue(jobID),
		Attempt:     int32(attempt),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ActionLog{}, domain.ErrNotFound
		}
		return domain.ActionLog{}, fmt.Errorf("repository.action.GetActionLog: %w", err)
	}
	return actionLogDomain(row), nil
}

// ListActionLogsByJob returns every attempt of a job, newest first — the
// dashboard drawer that debugs one action (P4-02).
func (r *ActionRepo) ListActionLogsByJob(ctx context.Context, jobID string) ([]domain.ActionLog, error) {
	rows, err := r.q.ListActionLogsByJob(ctx, uuidValue(jobID))
	if err != nil {
		return nil, fmt.Errorf("repository.action.ListActionLogsByJob: %w", err)
	}
	out := make([]domain.ActionLog, 0, len(rows))
	for _, row := range rows {
		out = append(out, actionLogDomain(row))
	}
	return out, nil
}

// ListActionLogsByErrorClass returns recent failures of one class (P3-12
// triage: how many AUTH vs RATE_LIMIT vs BANNED).
func (r *ActionRepo) ListActionLogsByErrorClass(ctx context.Context, class domain.ErrorClass, limit, offset *int) ([]domain.ActionLog, error) {
	l, o := ptrPage(limit, offset)
	rows, err := r.q.ListActionLogsByErrorClass(ctx, sqlcgen.ListActionLogsByErrorClassParams{
		ErrorClass: textOrNull(string(class)),
		Limit:      l,
		Offset:     o,
	})
	if err != nil {
		return nil, fmt.Errorf("repository.action.ListActionLogsByErrorClass: %w", err)
	}
	out := make([]domain.ActionLog, 0, len(rows))
	for _, row := range rows {
		out = append(out, actionLogDomain(row))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// converters
// ---------------------------------------------------------------------------

func actionJobDomain(row sqlcgen.ActionJob) domain.ActionJob {
	return domain.ActionJob{
		ID:          uuidString(row.ID),
		Type:        jobTypeDomain(row.Type),
		TargetID:    uuidString(row.TargetID),
		AccountID:   uuidString(row.AccountID),
		WorkerID:    derefStr(uuidStrPtr(row.WorkerID)),
		TemplateID:  derefStr(uuidStrPtr(row.TemplateID)),
		Status:      jobStatusDomain(row.Status),
		ScheduledAt: tsTimeOrZero(row.ScheduledAt),
		StartedAt:   tsTime(row.StartedAt),
		FinishedAt:  tsTime(row.FinishedAt),
		Attempts:    int(row.Attempts),
		Error:       derefStr(row.Error),
		CreatedAt:   tsTimeOrZero(row.CreatedAt),
	}
}

// LatestActionLogsByJobs returns the newest attempt of each job in one round
// trip (P3-13). The queue view pairs a job's live status with the verdict that
// explains it; without this the page would run one log query per row.
func (r *ActionRepo) LatestActionLogsByJobs(ctx context.Context, jobIDs []string) ([]domain.ActionLog, error) {
	if len(jobIDs) == 0 {
		return nil, nil
	}
	ids := make([]pgtype.UUID, 0, len(jobIDs))
	for _, id := range jobIDs {
		ids = append(ids, uuidValue(id))
	}
	rows, err := r.q.LatestActionLogsByJobs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("repository.action.LatestActionLogsByJobs: %w", err)
	}
	out := make([]domain.ActionLog, 0, len(rows))
	for _, row := range rows {
		out = append(out, actionLogDomain(row))
	}
	return out, nil
}

func actionLogDomain(row sqlcgen.ActionLog) domain.ActionLog {
	return domain.ActionLog{
		ID:              uuidString(row.ID),
		ActionJobID:     uuidString(row.ActionJobID),
		Attempt:         int(row.Attempt),
		Status:          attemptStatusDomain(row.Status),
		Verified:        row.Verified,
		WorkerID:        derefStr(uuidStrPtr(row.WorkerID)),
		TemplateID:      derefStr(uuidStrPtr(row.TemplateID)),
		RenderedText:    row.RenderedText,
		ResponseExcerpt: derefStr(row.ResponseExcerpt),
		ErrorClass:      derefStr(row.ErrorClass),
		ScreenshotURL:   derefStr(row.ScreenshotUrl),
		DurationMs:      int64(row.DurationMs),
		Ts:              tsTimeOrZero(row.Ts),
	}
}
