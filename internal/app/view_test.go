package app_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sliproad/beds24-mcp/internal/beds24test"
)

// The MIME type by which an app recognises a page it may display (MCP Apps).
const viewMIMEType = "text/html;profile=mcp-app"

// viewAddress finds the address of the connector's view the way an app
// does: in the description of a tool whose result the view draws.
func viewAddress(t *testing.T, s session) string {
	t.Helper()
	listed, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if tool.Name != "show_bookings" {
			continue
		}
		ui, _ := tool.Meta["ui"].(map[string]any)
		uri, _ := ui["resourceUri"].(string)
		if uri == "" {
			t.Fatalf("show_bookings names no view: _meta = %v", tool.Meta)
		}
		return uri
	}
	t.Fatal("there is no show_bookings tool")
	return ""
}

// TestViewIsOfferedToApps checks everything an app needs in order to show
// the connector's view: which tools name it, where the page is, what the
// page is allowed to do, and that the page keeps to that.
func TestViewIsOfferedToApps(t *testing.T) {
	h := newHarness(t)
	s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
	ctx := context.Background()
	uri := viewAddress(t, s)

	t.Run("the right tools name the view, and only they", func(t *testing.T) {
		// draws: the view shows the tool's result. called: a button in the
		// view may call the tool.
		type expectation struct{ draws, called bool }
		want := map[string]expectation{
			"show_bookings":                {draws: true, called: true},
			"preview_booking_dates_change": {draws: true, called: true},
			"preview_booking_note":         {draws: true},
			// The two writes are what "Confirm change" calls. They must not
			// draw a view of their own: an app would put a second frame
			// under the card the person has just pressed the button in.
			"update_booking_dates": {called: true},
			"add_booking_note":     {called: true},
		}
		listed, err := s.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range listed.Tools {
			expected := want[tool.Name]
			ui, _ := tool.Meta["ui"].(map[string]any)
			got, _ := ui["resourceUri"].(string)
			legacy, _ := tool.Meta["ui/resourceUri"].(string)
			if expected.draws {
				wantEqual(t, tool.Name+" view address", got, uri)
				// The key from earlier drafts, which some apps still read.
				wantEqual(t, tool.Name+" view address under the earlier key", legacy, uri)
				// A page can only stand in for a tool that changes nothing:
				// an app draws it without asking anyone.
				if !tool.Annotations.ReadOnlyHint {
					t.Errorf("%s draws the view but is not read-only", tool.Name)
				}
			} else if got != "" || legacy != "" {
				t.Errorf("%s names a view (%q) and should not", tool.Name, got+legacy)
			}
			visibility := toText(ui["visibility"])
			if expected.called {
				wantEqual(t, tool.Name+" visibility", visibility, "model\napp")
				wantEqual(t, tool.Name+" openai/widgetAccessible", tool.Meta["openai/widgetAccessible"], any(true))
			} else if visibility != "" {
				t.Errorf("%s states a visibility (%q) although the view never calls it", tool.Name, visibility)
			}
		}
	})

	t.Run("the page is listed and can be read", func(t *testing.T) {
		if !regexp.MustCompile(`^ui://beds24-mcp/view\.[0-9a-f]{10}\.html$`).MatchString(uri) {
			t.Errorf("the view's address is %q; it should be ui://beds24-mcp/view.<fingerprint>.html", uri)
		}
		listed, err := s.ListResources(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		wantEqual(t, "number of resources", len(listed.Resources), 1)
		wantEqual(t, "listed address", listed.Resources[0].URI, uri)
		wantEqual(t, "listed MIME type", listed.Resources[0].MIMEType, viewMIMEType)

		read, err := s.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatal(err)
		}
		wantEqual(t, "number of contents", len(read.Contents), 1)
		page := read.Contents[0]
		wantEqual(t, "address of the content", page.URI, uri)
		wantEqual(t, "MIME type of the content", page.MIMEType, viewMIMEType)
		if !strings.HasPrefix(page.Text, "<!doctype html>") {
			t.Errorf("the page does not start as an HTML document: %.40q", page.Text)
		}

		// What the page asks of the app that frames it: no network at all,
		// and a border around it.
		ui, _ := page.Meta["ui"].(map[string]any)
		csp, _ := ui["csp"].(map[string]any)
		for _, list := range []string{"connectDomains", "resourceDomains"} {
			domains, present := csp[list].([]any)
			if !present || len(domains) != 0 {
				t.Errorf("csp.%s = %v; the page must ask for no domain, in so many words", list, csp[list])
			}
		}
		wantEqual(t, "prefersBorder", ui["prefersBorder"], any(true))
		// A dedicated origin has a different format in every app, and Claude
		// refuses to draw a page that names one it does not recognise.
		if domain, present := ui["domain"]; present {
			t.Errorf("the page asks for an origin of its own (%v)", domain)
		}
	})

	t.Run("an address from before a deploy still shows the page", func(t *testing.T) {
		current, err := s.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatal(err)
		}
		earlier, err := s.ReadResource(ctx, &mcp.ReadResourceParams{URI: "ui://beds24-mcp/view.0123456789.html"})
		if err != nil {
			t.Fatalf("reading the page at an earlier address: %v", err)
		}
		wantEqual(t, "page at an earlier address", earlier.Contents[0].Text, current.Contents[0].Text)
		wantEqual(t, "its MIME type", earlier.Contents[0].MIMEType, viewMIMEType)

		// Nothing else is served. In particular no address reaches a file.
		for _, other := range []string{"ui://beds24-mcp/other.html", "ui://beds24-mcp/view.html/../../go.mod", "file:///etc/passwd", "ui://elsewhere/view.0123456789.html"} {
			if _, err := s.ReadResource(ctx, &mcp.ReadResourceParams{URI: other}); err == nil {
				t.Errorf("reading %q succeeded", other)
			}
		}
	})

	t.Run("the page keeps to itself", func(t *testing.T) {
		read, err := s.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatal(err)
		}
		page := read.Contents[0].Text

		// Nothing is loaded from anywhere, and nothing is sent anywhere
		// except to the app around the page. The frame's rules would stop
		// most of this anyway; the page should not rely on them.
		for _, forbidden := range []string{
			"http://", "https://", "//cdn", "<link", "<img", "<iframe", "@import", "url(",
			"fetch(", "XMLHttpRequest", "WebSocket", "EventSource", "sendBeacon", "importScripts",
			"localStorage", "sessionStorage", "document.cookie", "indexedDB",
		} {
			if strings.Contains(page, forbidden) {
				t.Errorf("the page contains %q", forbidden)
			}
		}
		// Text from a booking is only ever shown, never read as markup or
		// run as code.
		for _, forbidden := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "setAttribute(\"on", "srcdoc"} {
			if strings.Contains(page, forbidden) {
				t.Errorf("the page uses %q", forbidden)
			}
		}
		// A change is made only on a real press of a button.
		wantContains(t, page, "event.isTrusted")

		// It speaks the protocol apps expect ...
		for _, method := range []string{`"ui/initialize"`, `"ui/notifications/initialized"`, `"ui/notifications/tool-result"`, `"ui/notifications/size-changed"`, `"tools/call"`, `protocolVersion: "2026-01-26"`} {
			wantContains(t, page, method)
		}
		// ... calls only tools that exist and say they may be called by it ...
		called := map[string]bool{"show_bookings": true, "preview_booking_dates_change": true, "update_booking_dates": true, "add_booking_note": true}
		for _, match := range regexp.MustCompile(`(?:callTool\(|tool: )"([a-z_]+)"`).FindAllStringSubmatch(page, -1) {
			if !called[match[1]] {
				t.Errorf("the page calls %s, which does not say the view may call it", match[1])
			}
			delete(called, match[1])
		}
		for name := range called {
			t.Errorf("%s says the view may call it, but the page never does", name)
		}
		// ... and carries the two labels the demo spec asks for wherever the
		// demo shows up.
		wantContains(t, page, "Unofficial demo by Slip Road.")
		wantContains(t, page, "Not affiliated with Beds24.")
	})
}

// TestRefusalsCarryAReasonForTheView checks the one-word reason that goes
// with a refusal a person can run into by pressing a button in the view.
// The sentence is written for the assistant; the view turns the reason into
// words for a person.
func TestRefusalsCarryAReasonForTheView(t *testing.T) {
	const key = "dev.sliproad/refusal"
	extend := func(h *harness) map[string]any {
		return map[string]any{"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15"}
	}
	commit := func(h *harness, s session) map[string]any {
		arguments := extend(h)
		arguments["confirmation_token"] = h.mustCall(s, "preview_booking_dates_change", extend(h))["confirmation_token"]
		return arguments
	}

	t.Run("the note was already added with this token", func(t *testing.T) {
		// The person presses "Confirm change" in the view, and then the
		// assistant, which holds the same token, tries to add the note too.
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		preview := h.mustCall(s, "preview_booking_note", map[string]any{"booking_id": h.emma, "note": "Late arrival."})
		arguments := map[string]any{"booking_id": h.emma, "note": "Late arrival.", "confirmation_token": preview["confirmation_token"]}
		h.mustCall(s, "add_booking_note", arguments)

		again := h.callTool(s, "add_booking_note", arguments)
		wantEqual(t, "isError", again.IsError, true)
		wantEqual(t, "reason", again.Meta[key], any("used"))
		// The assistant is told that the change exists and where to look. It
		// must not be told to preview again: that is how a note gets added
		// twice.
		wantContains(t, text(again), "the change it confirms has been made")
		wantContains(t, text(again), "Use get_booking")
		if strings.Contains(text(again), "has changed since it was previewed") {
			t.Errorf("the second attempt was answered as if someone else had changed the booking: %s", text(again))
		}
		wantEqual(t, "writes to Beds24", h.fake.Writes(), 1)
		after, _ := h.fake.Booking(ownerA, h.emma)
		wantEqual(t, "notes", after.Notes, "Late arrival.")
	})

	t.Run("the dates were already changed with this token", func(t *testing.T) {
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		arguments := commit(h, s)
		h.mustCall(s, "update_booking_dates", arguments)
		// The second attempt is stopped before the token is even looked at:
		// the booking already has these dates. That sentence serves a person
		// and an assistant alike, so it needs no reason.
		again := h.mustRefuse(s, "update_booking_dates", arguments)
		wantContains(t, again, "already runs from 2027-01-10 to 2027-01-15")
		wantEqual(t, "writes to Beds24", h.fake.Writes(), 1)
	})

	t.Run("the token has expired", func(t *testing.T) {
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		arguments := commit(h, s)
		h.clock.Advance(11 * time.Minute)
		late := h.callTool(s, "update_booking_dates", arguments)
		wantEqual(t, "isError", late.IsError, true)
		wantEqual(t, "reason", late.Meta[key], any("expired"))
	})

	t.Run("the booking changed after the preview", func(t *testing.T) {
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		preview := h.mustCall(s, "preview_booking_note", map[string]any{"booking_id": h.emma, "note": "Late arrival."})
		h.fake.Edit(ownerA, h.emma, func(b *beds24test.Booking) { b.Notes = "Called at noon." })
		stale := h.callTool(s, "add_booking_note", map[string]any{"booking_id": h.emma, "note": "Late arrival.", "confirmation_token": preview["confirmation_token"]})
		wantEqual(t, "isError", stale.IsError, true)
		wantEqual(t, "reason", stale.Meta[key], any("changed"))
	})

	t.Run("the connection may not change bookings", func(t *testing.T) {
		h := newHarness(t)
		readOnly := h.fake.InviteCode(ownerA, "read:bookings", "read:bookings-personal", "read:inventory", "read:properties")
		s := h.mcpSession(h.connect(readOnly).Access)
		refused := h.callTool(s, "preview_booking_dates_change", extend(h))
		wantEqual(t, "isError", refused.IsError, true)
		wantEqual(t, "reason", refused.Meta[key], any("read_only"))
	})

	t.Run("other refusals carry none", func(t *testing.T) {
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		arguments := extend(h)
		arguments["confirmation_token"] = "yes-the-user-agreed"
		invented := h.callTool(s, "update_booking_dates", arguments)
		wantEqual(t, "isError", invented.IsError, true)
		if reason, present := invented.Meta[key]; present {
			t.Errorf("a made-up token was refused with the reason %v", reason)
		}
	})
}
