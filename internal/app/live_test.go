package app_test

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sliproad/beds24-mcp/internal/app"
	"github.com/sliproad/beds24-mcp/internal/config"
)

// TestLiveReadOnlyTools runs the real server against the real Beds24 API and
// calls every tool that only reads. It is skipped unless a refresh token is
// given:
//
//	BEDS24_REFRESH_TOKEN=... go test ./internal/app -run TestLiveReadOnlyTools -v
//
// The other tests in this package use a stand-in for Beds24. A stand-in can
// only be as right as its author's reading of the documentation, and this
// test is the check on that reading. It found three differences on the day
// it was written (see the package comment of beds24test).
//
// It cannot change anything in the account: the transport below lets GET
// requests through and nothing else. The log shows counts and reasons, not
// guests.
func TestLiveReadOnlyTools(t *testing.T) {
	refreshToken := os.Getenv("BEDS24_REFRESH_TOKEN")
	if refreshToken == "" {
		t.Skip("BEDS24_REFRESH_TOKEN is not set")
	}

	clock := &clock{now: time.Now()}
	gate := &readOnlyGate{refreshToken: refreshToken, real: &http.Client{Timeout: 20 * time.Second}}
	application, err := app.New(app.Options{
		Config: config.Config{
			PublicURL:     issuer,
			DatabasePath:  filepath.Join(t.TempDir(), "live.db"),
			EncryptionKey: []byte("0123456789abcdef0123456789abcdef"),
			Beds24BaseURL: "https://api.beds24.com/v2",
			PrivacyURL:    "https://sliproad.dev/privacy/",
			SupportEmail:  "support@sliproad.dev",
			RepositoryURL: "https://github.com/sliproad/beds24-mcp",
		},
		Version:    "live-test",
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:        clock.Now,
		Beds24HTTP: &http.Client{Transport: gate},
		Fetcher:    &http.Client{Transport: documentServer{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately not closed through the normal path that would disconnect
	// accounts; only the database is released.
	t.Cleanup(func() { application.Close() })

	h := &harness{t: t, app: application, clock: clock, documents: map[string]string{}}
	// Sign in through the real connect page. The gate answers the invite
	// code step with the existing token, so no new invite code is needed.
	granted := h.connect("stands-in-for-an-invite-code")
	t.Logf("signed in; granted: %s", granted.Scope)
	s := h.mcpSession(granted.Access)

	// --- list_properties
	properties := h.mustCall(s, "list_properties", nil)["properties"].([]any)
	if len(properties) == 0 {
		t.Fatal("the account has no properties")
	}
	rooms := 0
	for _, p := range properties {
		rooms += len(p.(map[string]any)["rooms"].([]any))
	}
	t.Logf("list_properties: %d properties, %d room types", len(properties), rooms)

	// --- search_bookings without dates: must include guests in the house
	today := time.Now().UTC()
	found := h.mustCall(s, "search_bookings", nil)
	t.Logf("search_bookings (no dates): %v current or upcoming stays; note: %v", found["returned"], found["note"])

	// --- every stay of the last 60 days, to have a real booking to look at
	recent := h.mustCall(s, "search_bookings", map[string]any{"departure_from": today.AddDate(0, 0, -60).Format("2006-01-02")})
	bookings := recent["bookings"].([]any)
	t.Logf("search_bookings (last 60 days onward): %d stays", len(bookings))

	// --- list_arrivals_departures for today and tomorrow
	for _, day := range []time.Time{today, today.AddDate(0, 0, 1)} {
		out := h.mustCall(s, "list_arrivals_departures", map[string]any{"date": day.Format("2006-01-02")})
		t.Logf("list_arrivals_departures %s: %d arrivals, %d departures", day.Format("2006-01-02"), len(out["arrivals"].([]any)), len(out["departures"].([]any)))
	}

	// --- get_availability for the next two weeks
	availability := h.mustCall(s, "get_availability", map[string]any{
		"first_night": today.Format("2006-01-02"), "last_night": today.AddDate(0, 0, 13).Format("2006-01-02"),
	})
	for _, entry := range availability["rooms"].([]any) {
		room := entry.(map[string]any)
		t.Logf("get_availability room %v: %v of 14 nights free; not free: %s", room["room_id"], room["free_nights"], describePeriods(room["unavailable_periods"]))
	}

	// --- show_bookings for the same two weeks
	period := h.mustCall(s, "show_bookings", map[string]any{
		"first_night": today.Format("2006-01-02"), "last_night": today.AddDate(0, 0, 13).Format("2006-01-02"),
	})
	t.Logf("show_bookings (next 14 nights): %v stays, more available: %v", period["returned"], period["more_available"])

	if len(bookings) == 0 {
		t.Log("no booking in the last 60 days, so get_booking and the two previews were not exercised")
		return
	}
	booking := bookings[0].(map[string]any)
	id := booking["booking_id"]

	// --- get_booking
	detail := h.mustCall(s, "get_booking", map[string]any{"booking_id": id})
	_, hasPrice := detail["price"]
	t.Logf("get_booking %v: status %v, %v to %v, %v nights, room named: %v, price shown: %v",
		id, detail["status"], detail["arrival"], detail["departure"], detail["nights"], detail["room"] != nil, hasPrice)
	if detail["arrival"] != booking["arrival"] || detail["departure"] != booking["departure"] {
		t.Errorf("get_booking and search_bookings disagree about booking %v", id)
	}

	// --- the two previews. They read, work out a change and return a
	// token; nothing is written, and the token is thrown away.
	departure, err := time.Parse("2006-01-02", detail["departure"].(string))
	if err != nil {
		t.Fatal(err)
	}
	preview := h.callTool(s, "preview_booking_dates_change", map[string]any{
		"booking_id": id, "new_arrival": detail["arrival"], "new_departure": departure.AddDate(0, 0, 1).Format("2006-01-02"),
	})
	if preview.IsError {
		t.Logf("preview_booking_dates_change (one night longer): refused: %s", text(preview))
	} else {
		out := structured(t, preview)
		// The summary names the guest, so only its ending is logged.
		_, reason, _ := strings.Cut(out["summary"].(string), ": ")
		t.Logf("preview_booking_dates_change (one night longer): can_apply=%v, conflicts=%s, reason: %s, %d warnings",
			out["can_apply"], describeConflicts(out["conflicts"]), reason, len(out["warnings"].([]any)))
	}
	note := h.callTool(s, "preview_booking_note", map[string]any{"booking_id": id, "note": "Read-only check by the connector's test suite. Not saved."})
	t.Logf("preview_booking_note: refused=%v, token issued=%v", note.IsError, !note.IsError && structured(t, note)["confirmation_token"] != nil)

	t.Logf("requests to Beds24: %d reads passed on, %d other requests blocked", gate.passed, gate.blocked)
	if gate.blocked != 0 {
		t.Errorf("the server tried %d request(s) that were not reads", gate.blocked)
	}
}

// readOnlyGate is the transport the live test gives the server. It passes
// GET requests on to Beds24 and refuses everything else, so the test cannot
// change or delete anything whatever the code under test does.
type readOnlyGate struct {
	refreshToken string
	real         *http.Client
	passed       int
	blocked      int
}

func (g *readOnlyGate) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/authentication/setup"):
		// The connect page exchanges an invite code here. The test has no
		// invite code, only the refresh token of an existing connection, so
		// it answers this one step itself: a fresh access token from the
		// real API, together with the refresh token it was given.
		renew, err := http.NewRequestWithContext(req.Context(), http.MethodGet, "https://api.beds24.com/v2/authentication/token", nil)
		if err != nil {
			return nil, err
		}
		renew.Header.Set("refreshToken", g.refreshToken)
		resp, err := g.real.Do(renew)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("renewing the access token: HTTP %d", resp.StatusCode)
		}
		// {"token":"…","expiresIn":86400} becomes {…,"refreshToken":"…"}.
		merged := strings.TrimSuffix(strings.TrimSpace(string(body)), "}") + `,"refreshToken":"` + g.refreshToken + `"}`
		g.passed++
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK",
			Header:  http.Header{"Content-Type": {"application/json"}},
			Body:    io.NopCloser(strings.NewReader(merged)),
			Request: req,
		}, nil
	case req.Method == http.MethodGet:
		g.passed++
		return g.real.Do(req)
	}
	// POST would write; DELETE on /authentication/token would cancel the
	// account's refresh token. Neither may reach Beds24 from a test.
	g.blocked++
	return nil, errors.New("blocked by the read-only test: " + req.Method + " " + req.URL.Path)
}
