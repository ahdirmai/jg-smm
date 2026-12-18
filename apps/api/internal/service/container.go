package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ahdirmai/jg-smm/apps/api/internal/domain"
	"github.com/ahdirmai/jg-smm/apps/api/internal/port"
)

// ContainerService is the operator-facing API for worker containers. It creates
// MANUAL containers (P1-19), lists the fleet with its accounts, and deletes
// them. The reconciler (P1-04) does the actual provisioning from the rows this
// service writes — the service never talks to the container platform.
type ContainerService struct {
	workers  port.WorkerStore
	accounts port.AccountStore
	packer   *Packer
	clock    port.Clock
	rnd      *rand.Rand
	// logs is the provisioner audit trail. Optional: nil keeps create/delete
	// working, only the per-card history stays unread.
	logs port.ProvisionLogStore
	// driver tears a container down at delete time. Optional: nil falls back to
	// leaving the platform work to the reconciler (the static tier has no
	// platform at all, so this is genuinely a no-op there).
	driver port.K8sClient
	// novnc allocates the live-view host port and writes the URL onto the row.
	// Optional: nil leaves novnc_service empty and the dashboard shows a
	// disabled Live view button instead of a dead link.
	novnc *NovncAllocator
	// waker resumes a PAUSED container before the live view is opened on it.
	// Optional: nil assumes it is running.
	waker *Waker
	// stream fans container lifecycle frames to dashboards over SSE (ADR 0010).
	// Optional: a nil publisher means the write still lands, the dashboard just
	// has to poll. Create/Delete publish so every open tab sees the fleet change
	// in real time instead of on its next refresh.
	stream port.StreamPublisher
	// control publishes ephemeral browser-open instructions to a worker's
	// noVNC display so an operator can drive Chrome manually without a login
	// flow.
	control port.Publisher
	// rpc closes browser contexts on a stateless pool worker, which has no
	// control channel. Optional: nil makes ClearSessions report the machines it
	// could not reach instead of silently claiming success.
	rpc port.WorkerRPC
	// slots is the fleet's worker-slot coordinator, swept by ClearSessions so a
	// cleared machine is not still "busy" to the scheduler until a TTL expires.
	// Optional: nil means the sweep is skipped.
	slots port.WorkerSlotCoordinator
	// loginWorkerName scopes ClearSessions and WorkerHealth/Wake RPCs to the
	// dedicated login machine when requested, so sleeping action VMs stay off.
	loginWorkerName string
	// Live-view ticket signer for the worker page. Optional; empty keeps the
	// admin live view unavailable rather than handing out a URL that 403s.
	novncSecret    string
	novncTicketTTL time.Duration
	logger         *slog.Logger
}

// ContainerConfig tunes the container service.
type ContainerConfig struct {
	Clock  port.Clock
	Logger *slog.Logger
	Stream port.StreamPublisher
	// Logs stores the provisioner audit rows the dashboard reads back per card.
	Logs port.ProvisionLogStore
	// Driver removes the platform container at delete time. Nil is valid: the
	// reconciler then owns teardown, which is correct for the static tier.
	Driver port.K8sClient
	// Novnc allocates the live-view host port and writes the URL onto the row.
	// Shared with the packer so the manual and AUTO paths cannot collide. Nil
	// is valid: novnc_service stays empty and the dashboard shows a disabled
	// Live view button instead of a dead link.
	Novnc *NovncAllocator
	// Control publishes ephemeral manual-browser messages to workers.
	Control port.Publisher
	// Waker resumes a PAUSED container when its live view is opened. Optional.
	Waker *Waker
	// Slots lets ClearSessions drop the (now false) busy markers.
	Slots port.WorkerSlotCoordinator
	// RPC reaches a pool worker over HTTPS. Needed to close the browsers a
	// stateless worker keeps in memory: there is no control channel on that
	// tier, so without RPC a "clear sessions" request has no transport.
	RPC port.WorkerRPC
	// LoginWorkerName restricts ClearSessions browser-clear RPCs to the login
	// machine so sleeping action workers are not woken up.
	LoginWorkerName string
	// NoVNCSecret signs the short-lived ticket on a worker's public noVNC URL.
	// Without it the worker page can link only to the unticketed page, which the
	// nginx gate rejects (403); live view must mint a ticket.
	NoVNCSecret string
	// NoVNCTicketTTL bounds that ticket. Zero falls back to five minutes.
	NoVNCTicketTTL time.Duration
}

// NewContainerService wires the service. packer may be nil; deletion then only
// removes the row (local/static tier has no pod to reap). stream may be nil;
// the fleet then reconciles on poll instead of push.
func NewContainerService(workers port.WorkerStore, accounts port.AccountStore, packer *Packer, cfg ContainerConfig) *ContainerService {
	if cfg.Clock == nil {
		cfg.Clock = systemClock{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &ContainerService{
		workers:         workers,
		accounts:        accounts,
		packer:          packer,
		clock:           cfg.Clock,
		logs:            cfg.Logs,
		driver:          cfg.Driver,
		stream:          cfg.Stream,
		control:         cfg.Control,
		novnc:           cfg.Novnc,
		waker:           cfg.Waker,
		rpc:             cfg.RPC,
		slots:           cfg.Slots,
		loginWorkerName: cfg.LoginWorkerName,
		novncSecret:     cfg.NoVNCSecret,
		novncTicketTTL:  cfg.NoVNCTicketTTL,
		// Per-worker coordinates are chosen once; a fresh source per service is
		// fine because stability is per-worker, not per-process.
		rnd:    rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), uint64(time.Now().UnixNano())>>1)),
		logger: cfg.Logger,
	}
}

// Create inserts a MANUAL container in the RUNNING desired state. The operator
// owns its whole life: it is never auto-deleted, even at zero accounts.
// An empty name gets a generated unique one. novncPort optionally pins the host
// port the live view publishes on; nil lets the service allocate one.
func (s *ContainerService) Create(ctx context.Context, name, region, location string, novncPort *int) (domain.Worker, error) {
	if region == "" {
		return domain.Worker{}, fmt.Errorf("%w: region is required", domain.ErrValidation)
	}
	// The DB enforces region ~ '^[A-Z]{2}$' (worker_region_iso). Validate here so
	// a lowercase or wrong-length region is a 400, not a leaked driver error.
	if len(region) != 2 || region != strings.ToUpper(region) {
		return domain.Worker{}, fmt.Errorf("%w: region must be ISO 3166-1 alpha-2 (two uppercase letters)", domain.ErrValidation)
	}
	if location == "" {
		return domain.Worker{}, fmt.Errorf("%w: location is required", domain.ErrValidation)
	}
	city, ok := domain.FindCity(location)
	if !ok {
		return domain.Worker{}, fmt.Errorf("%w: unknown location %q", domain.ErrValidation, location)
	}
	// A worker is anchored to one randomized point inside its city and keeps
	// it: a stable GPS fingerprint reads as a real account, a jumping one does
	// not. See domain.City.RandomPoint.
	lat, lng := city.RandomPoint(s.rnd)
	if name == "" {
		name = newWorkerName(s.clock)
	}
	if len(name) > 64 {
		return domain.Worker{}, fmt.Errorf("%w: name too long (max 64)", domain.ErrValidation)
	}

	var novncURL *string
	if s.novnc != nil {
		var err error
		novncURL, err = s.novnc.Allocate(ctx, novncPort)
		if err != nil {
			return domain.Worker{}, err
		}
	}

	w, err := s.workers.Create(ctx, domain.Worker{
		Name:           name,
		ControlChannel: ptrString(domain.ControlChannel("pending")),
		ActionQueue:    ptrString(domain.ActionQueue("pending")),
		SessionPVC:     ptrString("pending"),
		NoVNCService:   novncURL,
		DesiredState:   domain.DesiredRunning,
		Source:         domain.SourceManual,
		Region:         region,
		Location:       &location,
		Latitude:       &lat,
		Longitude:      &lng,
		Status:         domain.WorkerPending,
		Generation:     1,
		ImageVersion:   "v0.1",
		CreatedAt:      s.clock.Now(),
	})
	if err != nil {
		if isDomainConflict(err) {
			return domain.Worker{}, fmt.Errorf("%w: container name %q already used", domain.ErrConflict, name)
		}
		return domain.Worker{}, fmt.Errorf("container service: create: %w", err)
	}
	s.logger.Info("container created (manual)", "workerId", w.ID, "name", w.Name, "region", region)
	// Push the new container to every open dashboard so the card appears
	// immediately. The caller's own POST response carries the same row, but
	// other tabs and the optimistic insert path reconcile from this frame.
	s.publishContainer(ctx, w, nil)
	return w, nil
}

// Logs returns the provisioner audit trail for one worker, newest first. The
// dashboard reads this on a PENDING card so a slow or failed provision says
// why instead of looking stuck (F-07).
func (s *ContainerService) Logs(ctx context.Context, workerID string, limit int) ([]domain.ProvisionLog, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if s.logs == nil {
		return nil, nil
	}
	logs, err := s.logs.ListByWorker(ctx, workerID, limit)
	if err != nil {
		return nil, fmt.Errorf("container service: logs: %w", err)
	}
	return logs, nil
}

// List returns every container with the accounts it hosts.
func (s *ContainerService) List(ctx context.Context) ([]ContainerView, error) {
	workers, err := listAllWorkers(ctx, s.workers)
	if err != nil {
		return nil, fmt.Errorf("container service: list: %w", err)
	}
	views := make([]ContainerView, 0, len(workers))
	for i := range workers {
		w := workers[i]
		accounts, err := s.accounts.ListByWorker(ctx, w.ID)
		if err != nil {
			s.logger.Warn("container service: list accounts failed", "workerId", w.ID, "err", err)
		}
		views = append(views, toContainerView(w, accounts))
	}
	return views, nil
}

// WorkerHealth is one worker's live reachability. It is produced by an
// explicit probe: on boxd, GET /healthz is itself the inbound request that
// wakes a hibernated microVM, so there is no passive way to ask a sleeping
// machine whether it is asleep. The UI calls this only when it is about to
// block or after the operator presses Start.
type WorkerHealth struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Status       string     `json:"status"`
	Awake        bool       `json:"awake"`
	AccountID    *string    `json:"accountId,omitempty"`
	Error        string     `json:"error,omitempty"`
	LastActionAt *time.Time `json:"lastActionAt,omitempty"`
}

// WorkerHealth probes every configured worker concurrently. A worker with no
// endpoint is reported unavailable rather than silently omitted: the gate must
// be able to name the machine that cannot be started.
func (s *ContainerService) filterWorkersByRole(workers []domain.Worker, role string) []domain.Worker {
	if role == "" || s.loginWorkerName == "" {
		return workers
	}
	out := make([]domain.Worker, 0, len(workers))
	for _, w := range workers {
		isLogin := w.Name == s.loginWorkerName
		if role == "login" && isLogin {
			out = append(out, w)
		} else if role == "action" && !isLogin {
			out = append(out, w)
		}
	}
	return out
}

func (s *ContainerService) WorkerHealth(ctx context.Context) ([]WorkerHealth, error) {
	return s.WorkerHealthForRole(ctx, "")
}

func (s *ContainerService) WorkerHealthForRole(ctx context.Context, role string) ([]WorkerHealth, error) {
	workers, err := s.workers.List(ctx, port.WorkerFilter{Limit: 1000})
	if err != nil {
		return nil, fmt.Errorf("container service: list workers: %w", err)
	}
	workers = s.filterWorkersByRole(workers, role)
	out := make([]WorkerHealth, len(workers))
	var wg sync.WaitGroup
	probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	for i := range workers {
		w := workers[i]
		out[i] = WorkerHealth{ID: w.ID, Name: w.Name, Status: string(w.Status), LastActionAt: w.LastActionAt}
		if w.EndpointURL == nil || *w.EndpointURL == "" || s.rpc == nil {
			out[i].Error = "worker has no RPC endpoint"
			continue
		}
		wg.Add(1)
		go func(i int, endpoint string) {
			defer wg.Done()
			accountID, err := s.rpc.BusyAccount(probeCtx, endpoint)
			if err != nil {
				out[i].Error = err.Error()
				return
			}
			out[i].Awake = true
			if accountID != "" {
				out[i].AccountID = &accountID
			}
		}(i, *w.EndpointURL)
	}
	wg.Wait()
	return out, nil
}

// WakeWorkers sends one authenticated keepalive to every configured worker,
// which is the explicit "start" action for a boxd microVM. The health probe
// follows so the caller gets the post-wake state in one round trip.
func (s *ContainerService) WakeWorkers(ctx context.Context) ([]WorkerHealth, error) {
	return s.WakeWorkersForRole(ctx, "")
}

func (s *ContainerService) WakeWorkersForRole(ctx context.Context, role string) ([]WorkerHealth, error) {
	workers, err := s.workers.List(ctx, port.WorkerFilter{Limit: 1000})
	if err != nil {
		return nil, fmt.Errorf("container service: list workers: %w", err)
	}
	workers = s.filterWorkersByRole(workers, role)
	if s.rpc == nil {
		return nil, fmt.Errorf("%w: worker RPC is not configured", domain.ErrUnavailable)
	}
	var wg sync.WaitGroup
	for i := range workers {
		w := workers[i]
		if w.EndpointURL == nil || *w.EndpointURL == "" {
			continue
		}
		wg.Add(1)
		go func(endpoint string) {
			defer wg.Done()
			_ = s.rpc.PingKeepalive(ctx, endpoint)
		}(*w.EndpointURL)
	}
	wg.Wait()
	return s.WorkerHealthForRole(ctx, role)
}

// OpenWorkerLiveView mints a ticketed noVNC URL for a worker, without an
// account. The worker page needs this: the standing `novnc_service` URL has no
// ticket, and the nginx gate intentionally rejects its WebSocket.
func (s *ContainerService) OpenWorkerLiveView(ctx context.Context, workerID string) (string, error) {
	if s.novncSecret == "" {
		return "", fmt.Errorf("%w: live view is not configured (no ticket secret)", domain.ErrUnavailable)
	}
	w, err := s.workers.GetByID(ctx, workerID)
	if err != nil {
		return "", fmt.Errorf("container service: worker: %w", err)
	}
	if w.NoVNCService == nil || *w.NoVNCService == "" {
		return "", fmt.Errorf("%w: worker %s has no live-view URL", domain.ErrConflict, w.Name)
	}
	ttl := s.novncTicketTTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	ticket, err := SignLiveViewTicket(s.novncSecret, ticketWorkerIdentity(w), TicketExpiry(s.clock.Now(), ttl))
	if err != nil {
		return "", fmt.Errorf("container service: sign live-view ticket: %w", err)
	}
	return BuildProtectedNoVNCURL(*w.NoVNCService, ticket), nil
}

// Delete tears a container down: accounts are released first (so an AUTO
// container reaps cleanly), the platform resources are removed, then the row
// goes. The order matters: the row is the reconciler's only view of desired
// state, so deleting it first leaves the container orphaned forever — nothing
// remains that wants it gone. With the row still present and desired=STOPPED,
// the reconciler's own delete pass converges it.
func (s *ContainerService) Delete(ctx context.Context, workerID string) error {
	w, err := s.workers.GetByID(ctx, workerID)
	if err != nil {
		return fmt.Errorf("container service: get: %w", err)
	}

	accounts, err := s.accounts.ListByWorker(ctx, workerID)
	if err != nil {
		return fmt.Errorf("container service: list accounts: %w", err)
	}
	for _, a := range accounts {
		if s.packer != nil {
			if err := s.packer.Release(ctx, a.ID); err != nil {
				// Keep going: a failed release must not strand the container.
				s.logger.Warn("container service: release account failed", "accountId", a.ID, "err", err)
			}
			continue
		}
		if _, err := s.accounts.Unassign(ctx, a.ID); err != nil {
			s.logger.Warn("container service: unassign failed", "accountId", a.ID, "err", err)
		}
	}

	if w.DesiredState == domain.DesiredRunning {
		// Flip to STOPPED with the row still in place so the reconciler's delete
		// branch sees it and tears the container + volumes down. Removing the
		// row here would orphan the container: the sweeper's ListRunning would
		// report it, but only after the 60s grace and only for a driver whose
		// ids are label-derived.
		w.DesiredState = domain.DesiredStopped
		if _, err := s.workers.Update(ctx, w); err != nil {
			return fmt.Errorf("container service: mark stopped: %w", err)
		}
		if s.driver != nil {
			if err := s.driver.DeleteWorker(ctx, workerID); err != nil {
				// The row still says STOPPED, so the reconciler retries next tick
				// and the sweep covers a driver that is temporarily unreachable.
				s.logger.Warn("container service: platform delete failed; reconciler will retry", "workerId", workerID, "err", err)
			}
		}
	}

	if err := s.workers.Delete(ctx, workerID); err != nil {
		return fmt.Errorf("container service: delete: %w", err)
	}
	s.logger.Info("container deleted", "workerId", workerID, "source", w.Source)
	// Tell every dashboard to drop the card. The frame carries the id; the FE
	// reconciles by removal, so a concurrent refetch cannot resurrect it.
	if s.stream != nil {
		payload, err := json.Marshal(map[string]any{
			"id":      workerID,
			"removed": true,
		})
		if err == nil {
			s.stream.Publish(ctx, port.EventProvisionUpdated, payload)
		}
	}
	return nil
}

// ContainerView is a container with its hosted accounts (read model).
//
// JSON tags matter: this struct is marshaled directly onto the SSE stream
// (provision-updated, worker-health), and the browser reconciles those frames
// against the same Container type the REST API returns. The API layer maps
// through toContainerResponse, so the field names here must stay in lockstep
// with that mapping or the dashboard frames and the dashboard fetch would
// disagree about a card's shape.
type ContainerView struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	DesiredState domain.DesiredState `json:"desiredState"`
	Source       domain.WorkerSource `json:"source"`
	Region       string              `json:"region"`
	// Location + Latitude/Longitude are the worker's frozen GPS point: the city
	// it operates from and one randomized coordinate inside it. Empty on rows
	// created before worker geolocation existed.
	Location    *string             `json:"location"`
	Latitude    *float64            `json:"latitude"`
	Longitude   *float64            `json:"longitude"`
	Status      domain.WorkerStatus `json:"status"`
	Generation  int                 `json:"generation"`
	ObservedGen *int                `json:"observedGeneration"`
	Accounts    []AccountSummary    `json:"accounts"`
	CreatedAt   time.Time           `json:"createdAt"`
	// NovncURL is the browser-reachable live-view URL (P4-08), or empty when
	// the worker has not reported one (unpublished or pre-heartbeat).
	NovncURL string `json:"novncUrl"`
}

// ToContainerView builds the read model for a single worker. Exported so the
// HTTP layer can shape a freshly created container the same way as a listed one.
func ToContainerView(w domain.Worker, accounts []domain.Account) ContainerView {
	return toContainerView(w, accounts)
}

func toContainerView(w domain.Worker, accounts []domain.Account) ContainerView {
	views := make([]AccountSummary, 0, len(accounts))
	for _, a := range accounts {
		views = append(views, AccountSummary{
			ID:         a.ID,
			Platform:   a.Platform,
			Username:   a.Username,
			AuthStatus: a.AuthStatus,
			Status:     a.Status,
		})
	}
	return ContainerView{
		ID:           w.ID,
		Name:         w.Name,
		DesiredState: w.DesiredState,
		Source:       w.Source,
		Region:       w.Region,
		Location:     w.Location,
		Latitude:     w.Latitude,
		Longitude:    w.Longitude,
		Status:       w.Status,
		Generation:   w.Generation,
		ObservedGen:  w.ObservedGen,
		Accounts:     views,
		CreatedAt:    w.CreatedAt,
		NovncURL:     derefStrPtr(w.NoVNCService),
	}
}

// isDomainConflict reports whether err is the domain-level conflict sentinel.
// The repository maps a unique-constraint violation to it, so this stays free
// of driver types.
func isDomainConflict(err error) bool {
	return err == domain.ErrConflict
}

// profileHosts is the per-platform host allowlist for the "open profile in the
// virtual browser" path. The dashboard derives the profile URL from
// platform + handle and the worker opens it in the account's live,
// session-hydrated Chromium — so an operator-supplied URL is a navigation
// primitive. Without this allowlist, a request could point a logged-in
// browser at the cloud metadata endpoint. Mirrors the FE profileUrlFor hosts;
// kept separate from action.go's platformHosts because that one is scoped to
// the MVP action platforms only.
var profileHosts = map[domain.Platform][]string{
	domain.PlatformInstagram: {"instagram.com", "www.instagram.com"},
	domain.PlatformThreads:   {"threads.net", "www.threads.net", "threads.com", "www.threads.com"},
	domain.PlatformTikTok:    {"tiktok.com", "www.tiktok.com"},
	domain.PlatformLinkedIn:  {"linkedin.com", "www.linkedin.com"},
	domain.PlatformX:         {"x.com", "www.x.com"},
	domain.PlatformYouTube:   {"youtube.com", "www.youtube.com"},
	domain.PlatformFacebook:  {"facebook.com", "www.facebook.com"},
}

// safeProfileURL is the open-profile SSRF floor: http/https on a host that
// belongs to the account's platform. A strict allowlist cannot drift the way
// a blocklist does. An empty url is valid (the worker opens about:blank).
func safeProfileURL(raw string, platform domain.Platform) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("%w: invalid profile URL: %v", domain.ErrValidation, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("%w: profile URL scheme must be http or https, got %q", domain.ErrValidation, u.Scheme)
	}
	hosts, ok := profileHosts[platform]
	if !ok {
		return "", fmt.Errorf("%w: no profile hosts configured for %q", domain.ErrValidation, platform)
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range hosts {
		if host == h {
			return raw, nil
		}
	}
	return "", fmt.Errorf("%w: %q host %q is not a %s profile", domain.ErrValidation, platform, host, platform)
}

// OpenBrowser asks the worker to open a page in the account's live,
// session-hydrated browser on its Xvfb display, so the noVNC live view shows
// the profile logged in. url may be empty (the worker opens about:blank, and
// no platform is needed for that). When a URL is present it is SSRF-guarded
// to the account's platform hosts. Requires a published noVNC URL.
func (s *ContainerService) OpenBrowser(ctx context.Context, workerID string, platform domain.Platform, url string) error {
	if s.control == nil {
		return fmt.Errorf("%w: control channel is not configured", domain.ErrUnavailable)
	}
	if strings.TrimSpace(url) != "" && !platform.Valid() {
		return fmt.Errorf("%w: unknown platform %q", domain.ErrValidation, platform)
	}
	w, err := s.workers.GetByID(ctx, workerID)
	if err != nil {
		return fmt.Errorf("container service: get: %w", err)
	}
	if w.NoVNCService == nil || *w.NoVNCService == "" {
		return fmt.Errorf("%w: worker has no live view to open a browser on", domain.ErrConflict)
	}
	if _, err := safeProfileURL(url, platform); err != nil {
		return err
	}
	// The live view is useless on a stopped container: noVNC has nothing
	// serving it. Resume first, so the operator's click actually shows a
	// browser instead of a connection error they cannot diagnose.
	if s.waker != nil {
		if err := s.waker.Wake(ctx, w.ID); err != nil {
			return fmt.Errorf("%w: could not start the container: %v", domain.ErrUnavailable, err)
		}
	}
	payload := map[string]string{}
	if url != "" {
		payload["url"] = url
	}
	msg, err := json.Marshal(map[string]any{
		"type":      "browser-open",
		"accountId": workerID,
		"platform":  platform,
		"payload":   payload,
	})
	if err != nil {
		return fmt.Errorf("container service: marshal control: %w", err)
	}
	if err := s.control.PublishControl(ctx, w.ID, msg); err != nil {
		return fmt.Errorf("container service: publish browser-open: %w", err)
	}
	s.logger.Info("browser-open dispatched", "workerId", w.ID, "platform", platform, "url", url)
	return nil
}

// SessionClearResult reports which workers were asked to close their browsers.
type SessionClearResult struct {
	Cleared []string `json:"cleared"`
	Failed  []struct {
		Worker string `json:"worker"`
		Error  string `json:"error"`
	} `json:"failed"`
}

// ClearSessions closes every browser context on every pool worker.
//
// The recovery case: a display still believes it is busy with an account no
// lease names, so nothing in the DB points at the tab that is actually open. A
// per-account close cannot reach it; only the machine itself can, and asking it
// to drop everything needs no account id at all.
//
// Best effort per worker on purpose: one unreachable machine must not hide the
// result for the rest, and the operator needs the list of what stayed open.
func (s *ContainerService) ClearSessions(ctx context.Context) SessionClearResult {
	res := SessionClearResult{Cleared: []string{}}
	workers, err := listAllWorkers(ctx, s.workers)
	if err != nil {
		res.Failed = append(res.Failed, struct {
			Worker string `json:"worker"`
			Error  string `json:"error"`
		}{Worker: "*", Error: err.Error()})
		return res
	}
	for _, w := range workers {
		if w.EndpointURL == nil || *w.EndpointURL == "" || s.rpc == nil {
			continue // not a reachable pool worker (legacy/static tier)
		}
		if s.loginWorkerName != "" && w.Name != s.loginWorkerName {
			continue // never wake sleeping action workers to clear interactive logins
		}
		// Empty account id = drop every parked login and the live view. Safe
		// because a worker serves one account at a time.
		if err := s.rpc.ClearAuth(ctx, *w.EndpointURL, ""); err != nil {
			res.Failed = append(res.Failed, struct {
				Worker string `json:"worker"`
				Error  string `json:"error"`
			}{Worker: w.Name, Error: err.Error()})
			s.logger.Warn("clear sessions: worker failed", "worker", w.Name, "err", err)
			continue
		}
		res.Cleared = append(res.Cleared, w.Name)
	}
	// The browser is gone, so the slot that described it is now a lie: whoever
	// held it would keep the machine "busy" until the TTL ran out, which is the
	// exact state this button exists to escape. Drop every slot on cleared
	// machines — the operator asked for a clean fleet, not a clean display.
	if cleared, err := s.clearAllSlots(ctx); err != nil {
		s.logger.Warn("clear sessions: sweep slots failed", "err", err)
	} else if cleared > 0 {
		s.logger.Info("clear sessions: dropped worker slots", "slots", cleared)
	}
	s.logger.Warn("operator cleared all worker browser sessions",
		"cleared", len(res.Cleared), "failed", len(res.Failed))
	return res
}

// clearAllSlots drops every worker slot in the coordinator.
//
// Typed as an optional interface (not added to port.WorkerSlotCoordinator)
// because the sweep is a recovery action, not part of the leasing contract:
// a coordinator without it still leases correctly, it just cannot be swept.
func (s *ContainerService) clearAllSlots(ctx context.Context) (int, error) {
	if s.slots == nil {
		return 0, nil
	}
	sweeper, ok := s.slots.(interface {
		ClearAllWorkerSlots(context.Context) (int, error)
	})
	if !ok {
		return 0, nil
	}
	return sweeper.ClearAllWorkerSlots(ctx)
}

// publishContainer fans the container out to dashboards as a provision-updated
// frame. The frame carries the full entity (ADR 0010) so the browser reconciles
// without a second fetch; accounts are optional and empty for a fresh create.
// A marshal failure is logged and swallowed: the write already succeeded, and
// the dashboard's next refresh still converges.
func (s *ContainerService) publishContainer(ctx context.Context, w domain.Worker, accounts []domain.Account) {
	if s.stream == nil {
		return
	}
	payload, err := json.Marshal(toContainerView(w, accounts))
	if err != nil {
		s.logger.Warn("container service: marshal stream frame failed", "workerId", w.ID, "err", err)
		return
	}
	s.stream.Publish(ctx, port.EventProvisionUpdated, payload)
}
