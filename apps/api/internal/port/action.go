package port

import (
	"context"
	"time"

	"github.com/ahdirmai/jg-smm/apps/api/internal/domain"
)

// ActionStore (P3-01) covers the action engine tables: ActionJob (the queue)
// and ActionLog (the per-attempt verdict). It is deliberately a separate store
// from ScrapeStore: the action path is written by worker callbacks, the scrape
// path by the ingestor, and keeping them apart stops a callback bug from
// corrupting scrape history.
type ActionStore interface {
	// Action jobs (the queue). Claim is FIFO per account, same shape as the
	// scrape scheduler.
	CreateActionJob(ctx context.Context, j domain.ActionJob) (domain.ActionJob, error)
	GetActionJob(ctx context.Context, id string) (domain.ActionJob, error)
	ClaimNextActionJob(ctx context.Context, accountID, workerID string) (domain.ActionJob, error)
	CompleteActionJob(ctx context.Context, id string, status domain.JobStatus, errMsg *string) (domain.ActionJob, error)
	// SetActionJobTemplate records which template produced a job's text, once a
	// template exists to record. The row is created before the text is composed,
	// so this is a post-claim write rather than an INSERT field.
	SetActionJobTemplate(ctx context.Context, id, templateID string) error
	// MarkActionJobDispatched requires a current RUNNING claim and records
	// the attempt/worker before the transport is called.
	MarkActionJobDispatched(ctx context.Context, id string, attempt int, workerID string) error
	RescheduleActionJobBeforeDispatch(ctx context.Context, id string, attempt int, scheduledAt time.Time) (domain.ActionJob, error)
	// RequeueFailedActionJob is the operator's manual retry. It keeps the
	// attempt sequence intact so old callbacks cannot target a newer run.
	RequeueFailedActionJob(ctx context.Context, id string, scheduledAt time.Time) (domain.ActionJob, error)
	// SetPendingActionJobsScheduledAt pulls every PENDING job forward to one
	// instant in a single statement and reports how many rows moved. It is the
	// whole of "run pending now": paging a set while rewriting its sort key is
	// how the previous implementation both double-counted and skipped rows.
	SetPendingActionJobsScheduledAt(ctx context.Context, scheduledAt time.Time) (int64, error)
	// CancelActionJob makes one job terminal. Cancellable states are PENDING and
	// RUNNING: the update cannot stop a worker mid-action, but it does stop the
	// job being re-claimed or swept back into the queue. A verified success
	// from the same dispatched attempt can still correct the status.
	CancelActionJob(ctx context.Context, id string) (domain.ActionJob, error)
	// CancelPendingActionJobs cancels the whole queued set in one statement and
	// reports how many rows moved, mirroring SetPendingActionJobsScheduledAt.
	CancelPendingActionJobs(ctx context.Context) (int64, error)
	ListActionJobs(ctx context.Context, limit, offset *int) ([]domain.ActionJob, error)
	ListActionJobsByStatus(ctx context.Context, status domain.JobStatus, limit, offset *int) ([]domain.ActionJob, error)
	ListActionJobsByAccount(ctx context.Context, accountID string, limit, offset *int) ([]domain.ActionJob, error)
	// ListCommentedAccountIDsByTargetURL reports which accounts already landed a
	// comment on this target. The URL is matched without its query string, so
	// the dashboard's canonical link and the operator's pasted one agree.
	ListCommentedAccountIDsByTargetURL(ctx context.Context, targetURL string) ([]string, error)
	// SweepStaleRunningJobs recovers stale unsent claims and fails dispatched
	// jobs whose outcome could not be determined.
	SweepStaleRunningJobs(ctx context.Context, staleAfter time.Duration) (int64, error)

	// RecordActionAttempt atomically persists the attempt and projects its
	// verdict. ErrNotFound means it has already been handled or is stale.
	RecordActionAttempt(ctx context.Context, l domain.ActionLog, status domain.JobStatus, retryAt *time.Time, jobError *string) error
	ListActionLogsByJob(ctx context.Context, jobID string) ([]domain.ActionLog, error)
	// LatestActionLogsByJobs is the queue view's read (P3-13): the newest
	// attempt of each job in one round trip, so a page never runs N queries.
	LatestActionLogsByJobs(ctx context.Context, jobIDs []string) ([]domain.ActionLog, error)
	ListActionLogsByErrorClass(ctx context.Context, class domain.ErrorClass, limit, offset *int) ([]domain.ActionLog, error)
}
