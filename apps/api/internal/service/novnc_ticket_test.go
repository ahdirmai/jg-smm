package service

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ahdirmai/jg-smm/apps/api/internal/domain"
)

const ticketSecret = "test-secret-32-bytes-minimum-value"

// A ticket opens exactly the worker it was minted for, until it expires.
func TestLiveViewTicketLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	exp := TicketExpiry(now, 5*time.Minute)

	ticket, err := SignLiveViewTicket(ticketSecret, "smm-worker-03", exp)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := VerifyLiveViewTicket(ticketSecret, ticket, "smm-worker-03", now); err != nil {
		t.Fatalf("a fresh ticket must verify: %v", err)
	}

	cases := []struct {
		name   string
		secret string
		ticket string
		worker string
		at     time.Time
	}{
		{"wrong secret", "another-secret", ticket, "smm-worker-03", now},
		{"wrong worker", ticketSecret, ticket, "smm-worker-07", now},
		{"expired", ticketSecret, ticket, "smm-worker-03", exp},
		{"past expiry", ticketSecret, ticket, "smm-worker-03", exp.Add(time.Second)},
		{"tampered mac", ticketSecret, ticket[:len(ticket)-1] + "0", "smm-worker-03", now},
		{"malformed", ticketSecret, "only.two", "smm-worker-03", now},
		{"empty", ticketSecret, "", "smm-worker-03", now},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := VerifyLiveViewTicket(tc.secret, tc.ticket, tc.worker, tc.at); err == nil {
				t.Fatalf("expected rejection")
			}
		})
	}

	// An empty configured secret disables minting rather than minting with "".
	if _, err := SignLiveViewTicket("", "smm-worker-03", exp); err == nil {
		t.Fatalf("signing with no secret must fail: every boxd worker would accept it")
	}
}

// The ticket has to reach the WebSocket, not just the HTML page: noVNC forwards
// the `path` query as the socket path, so the ticket must be inside it, escaped.
func TestProtectedNoVNCURLCarriesTicketIntoTheSocketPath(t *testing.T) {
	now := time.Now()
	ticket, err := SignLiveViewTicket(ticketSecret, "smm-worker-03", TicketExpiry(now, time.Minute))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	for _, tc := range []struct {
		base, path string
	}{
		{"https://smm-worker-03.boxd.sh", "websockify?ticket="},
		{"https://smm-worker-03.boxd.sh/", "websockify?ticket="},
		{"https://smm-worker-03.boxd.sh/vnc.html", "websockify?ticket="},
		{"https://smm-worker-03.boxd.sh/novnc", "novnc/websockify?ticket="},
		{"https://smm-worker-03.boxd.sh/novnc/vnc.html", "novnc/websockify?ticket="},
	} {
		got := BuildProtectedNoVNCURL(tc.base, ticket)
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse %q: %v", got, err)
		}
		if !strings.HasSuffix(u.Path, "/vnc.html") {
			t.Fatalf("%q: not a vnc.html URL", got)
		}
		if u.Query().Get("autoconnect") != "true" {
			t.Fatalf("%q: autoconnect missing", got)
		}
		inner := u.Query().Get("path")
		// noVNC prepends "/" to this value, so it must be relative. A leading
		// slash became "//websockify", which nginx does not route.
		if !strings.HasPrefix(inner, tc.path) {
			t.Fatalf("%q: socket path = %q, want prefix %q", got, inner, tc.path)
		}
		innerTicket := strings.TrimPrefix(inner, tc.path)
		if innerTicket != ticket {
			t.Fatalf("%q: ticket mangled by escaping: %q", got, innerTicket)
		}
		if err := VerifyLiveViewTicket(ticketSecret, innerTicket, "smm-worker-03", now); err != nil {
			t.Fatalf("%q: the ticket in the socket path must verify: %v", got, err)
		}
	}
}

// The ticket must bind to the identity the worker itself verifies: its boot
// identity (container id) when the row knows it, else the row name. Signing the
// row name on a compose fleet made every WebSocket a 403.
func TestTicketWorkerIdentity(t *testing.T) {
	row := func(containerID *string) domain.Worker {
		return domain.Worker{Name: "smm-worker-1", ContainerID: containerID}
	}
	cases := []struct {
		name string
		w    domain.Worker
		want string
	}{
		{"boot identity wins", row(new("worker-abc123")), "worker-abc123"},
		{"empty container id falls back to name", row(new("")), "smm-worker-1"},
		{"nil container id falls back to name", row(nil), "smm-worker-1"},
	}
	for _, tc := range cases {
		if got := ticketWorkerIdentity(tc.w); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
