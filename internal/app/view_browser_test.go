package app_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sliproad/beds24-mcp/internal/beds24test"
)

// TestViewInABrowser shows the connector's view in a real browser and
// presses its buttons. It is skipped unless asked for:
//
//	VIEW_BROWSER=1 go test ./internal/app -run TestViewInABrowser -v
//
// It needs Chrome and Node.js, and it opens a local port, so it is not part
// of the normal run. Set VIEW_SHOTS to a folder to keep a picture of every
// state, and CHROME to the browser's path if it is not found.
//
// Everything is real except the two ends:
//
//   - the page is the one the server hands out over MCP, loaded under the
//     content security policy an app applies when a page asks for nothing;
//   - every tool call the page makes goes to the real server, through the
//     MCP client, as an app would pass it on;
//   - Beds24 is the stand-in, and Claude or ChatGPT is testdata/view-host.html,
//     which plays the app's part of the MCP Apps conversation.
//
// The presses are real ones, made through the browser's debugging protocol
// (testdata/view-driver.mjs). That matters: the page ignores a click made by
// a script, and a test that clicked from inside the page would prove nothing.
func TestViewInABrowser(t *testing.T) {
	if os.Getenv("VIEW_BROWSER") == "" {
		t.Skip("VIEW_BROWSER is not set")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("Node.js is needed to drive the browser: ", err)
	}
	chrome := findChrome(t)

	// --- the connector, with a few more stays than the other tests use -------
	h := newHarness(t)
	// Hannah is on request, which the chart draws as an outline. She arrives in
	// the garden studio the day after Olivia leaves.
	hannah := h.fake.AddBooking(ownerA, beds24test.Booking{
		RoomID: 112, Arrival: "2027-01-13", Departure: "2027-01-16", Status: "request",
		FirstName: "Hannah", LastName: "Reed", Adults: 2, Children: 1,
	})
	// A guest who tries to put markup and a script on the page by way of a
	// name. The page must show the characters and do nothing else.
	h.fake.AddBooking(ownerA, beds24test.Booking{
		RoomID: 112, Arrival: "2027-01-16", Departure: "2027-01-18",
		FirstName: `<img src=x onerror="document.title='hacked'">`, LastName: "<b>Bold</b>", Adults: 1,
	})
	withPrices := h.fake.InviteCode(ownerA, append(slices.Clone(beds24test.AllScopes), beds24test.Financial)...)
	s := h.mcpSession(h.connect(withPrices).Access)

	// The page, as an app receives it.
	read, err := s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: viewAddress(t, s)})
	if err != nil {
		t.Fatal(err)
	}
	page := read.Contents[0].Text

	// --- a small web server for the browser ------------------------------------
	mux := http.NewServeMux()
	mux.HandleFunc("GET /view.html", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// What the MCP Apps specification tells an app to enforce for a page
		// that declares no domains.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self' data:; connect-src 'none'")
		io.WriteString(w, page)
	})
	mux.HandleFunc("GET /host.html", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join("testdata", "view-host.html"))
	})
	// A browser asks for this by itself; a 404 would be reported as a fault.
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /call", func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if call.Arguments == nil {
			call.Arguments = map[string]any{}
		}
		// A context of its own, not the request's: the request's context
		// says "this arrived on 127.0.0.1", and the MCP server would take the
		// call for one that reached a local server under a foreign host name
		// and refuse it.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, err := s.CallTool(ctx, &mcp.CallToolParams{Name: call.Name, Arguments: call.Arguments})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	// --- what to do in the browser -----------------------------------------------
	type step map[string]string
	type scene struct {
		Name     string            `json:"name"`
		Query    map[string]string `json:"query"`
		Steps    []step            `json:"steps"`
		Viewport int               `json:"viewport,omitempty"`
		Dark     bool              `json:"dark,omitempty"`
	}
	arguments := func(v map[string]any) string {
		encoded, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	week := arguments(map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-18"})
	chartOnly := []step{{"wait": ".grid"}, {"snap": "chart"}}

	scenes := []scene{
		{
			// One week, up to the preview and no further: nothing changes.
			// The picture in the README is taken here.
			Name:  "a week",
			Query: map[string]string{"tool": "show_bookings", "args": arguments(map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-15"})},
			Steps: []step{
				{"wait": ".grid"}, {"snap": "chart"},
				{"click": ".stay", "text": "Emma Smith"}, {"wait": ".panel"},
				{"click": "button.secondary", "text": "Extend by one night"}, {"wait": "button.primary"}, {"snap": "preview"}, {"shot": "00-a-week"},
			},
		},
		{
			// The whole path from the chart: pick a stay, ask for one more
			// night, read the preview, confirm.
			Name:  "chart",
			Query: map[string]string{"tool": "show_bookings", "args": week},
			Steps: []step{
				{"wait": ".grid"}, {"snap": "chart"}, {"shot": "01-chart"},
				{"click": ".stay", "text": "Emma Smith"}, {"wait": ".panel"}, {"snap": "panel"}, {"shot": "02-stay-selected"},
				{"click": "button.secondary", "text": "Extend by one night"}, {"wait": "button.primary"}, {"snap": "preview"}, {"shot": "03-preview-in-chart"},
				{"click": "button.primary", "text": "Confirm change"}, {"waitText": "Change made in Beds24."}, {"snap": "done"}, {"shot": "04-changed-in-chart"},
			},
		},
		{
			// The assistant previewed a change of dates; the person confirms.
			Name:  "dates card",
			Query: map[string]string{"tool": "preview_booking_dates_change", "args": arguments(map[string]any{"booking_id": h.noah, "new_arrival": "2027-01-16", "new_departure": "2027-01-20"})},
			Steps: []step{
				{"wait": "button.primary"}, {"snap": "card"}, {"shot": "05-dates-card"},
				{"click": "button.primary", "text": "Confirm change"}, {"waitText": "Change made in Beds24."}, {"snap": "done"}, {"shot": "06-dates-changed"},
			},
		},
		{
			Name:  "note card",
			Query: map[string]string{"tool": "preview_booking_note", "args": arguments(map[string]any{"booking_id": h.olivia, "note": "Late arrival, around 10 PM.\nKey is in the lockbox."})},
			Steps: []step{
				{"wait": "button.primary"}, {"snap": "card"}, {"shot": "07-note-card"},
				{"click": "button.primary", "text": "Confirm change"}, {"waitText": "Change made in Beds24."}, {"snap": "done"}, {"shot": "08-note-added"},
			},
		},
		{
			// Olivia cannot stay on: Hannah has the studio from the 13th.
			Name:  "a change that cannot be made",
			Query: map[string]string{"tool": "preview_booking_dates_change", "args": arguments(map[string]any{"booking_id": h.olivia, "new_arrival": "2027-01-10", "new_departure": "2027-01-15"})},
			Steps: []step{{"wait": ".cannot"}, {"snap": "card"}, {"shot": "09-cannot"}},
		},
		{
			// The assistant made the change before the person pressed the button.
			Name:  "already confirmed elsewhere",
			Query: map[string]string{"spend": "1", "tool": "preview_booking_note", "args": arguments(map[string]any{"booking_id": hannah, "note": "Asked for a cot."})},
			Steps: []step{
				{"wait": "button.primary"},
				{"click": "button.primary", "text": "Confirm change"}, {"waitText": "already confirmed"}, {"snap": "refused"}, {"shot": "10-already-confirmed"},
			},
		},
		{
			Name:  "a preview that has expired",
			Query: map[string]string{"expire": "1", "tool": "preview_booking_note", "args": arguments(map[string]any{"booking_id": hannah, "note": "Vegetarian breakfast."})},
			Steps: []step{{"waitText": "This preview has expired."}, {"snap": "card"}, {"shot": "11-expired"}},
		},
		{
			// An app that does not pass a page's tool calls on, and says so.
			Name:  "an app that calls no tools for a page",
			Query: map[string]string{"caps": "none", "tool": "preview_booking_note", "args": arguments(map[string]any{"booking_id": hannah, "note": "Vegetarian breakfast."})},
			Steps: []step{
				{"wait": "button.primary"}, {"snap": "card"},
				{"click": "button.primary", "text": "Confirm change"}, {"waitText": "answer yes in the conversation"}, {"snap": "refused"}, {"shot": "12-app-calls-no-tools"},
			},
		},
		{
			// An app that tries and fails. Nobody knows how far the call got.
			Name:  "an app that fails on the way",
			Query: map[string]string{"caps": "broken", "tool": "preview_booking_note", "args": arguments(map[string]any{"booking_id": hannah, "note": "Vegetarian breakfast."})},
			Steps: []step{
				{"wait": "button.primary"},
				{"click": "button.primary", "text": "Confirm change"}, {"waitText": "it is not known whether the change was made"}, {"snap": "refused"},
			},
		},
		{
			// A conversation opened again later: the page starts, the result
			// never comes. The wait is cut short by calling what the page's
			// own timer would call.
			Name:  "opened again without a result",
			Query: map[string]string{"hold": "1", "tool": "show_bookings", "args": week},
			Steps: []step{
				{"waitText": "Loading bookings for"}, {"snap": "loading"},
				{"run": "win.stopWaiting()"}, {"wait": "button.secondary"}, {"snap": "asked"},
				{"click": "button.secondary", "text": "Load these bookings"}, {"wait": ".grid"}, {"snap": "chart"},
			},
		},
		{
			Name:  "an empty period",
			Query: map[string]string{"tool": "show_bookings", "args": arguments(map[string]any{"first_night": "2027-03-01", "last_night": "2027-03-07"})},
			Steps: []step{{"wait": ".grid"}, {"snap": "chart"}, {"shot": "13-empty"}},
		},
		{
			Name:  "a refused request",
			Query: map[string]string{"tool": "show_bookings", "args": arguments(map[string]any{"first_night": "2027-01-18", "last_night": "2027-01-09"})},
			Steps: []step{{"wait": ".problem"}, {"snap": "problem"}},
		},
		{
			// Ninety-two nights: the chart scrolls sideways inside its frame.
			Name:  "the longest period",
			Query: map[string]string{"tool": "show_bookings", "args": arguments(map[string]any{"first_night": "2027-01-09", "last_night": "2027-04-10"})},
			Steps: append(slices.Clone(chartOnly), step{"shot": "14-three-months"}),
		},
		{
			Name: "dark", Dark: true,
			Query: map[string]string{"theme": "dark", "tool": "show_bookings", "args": week},
			Steps: append(slices.Clone(chartOnly), step{"click": ".stay", "text": "Hannah"}, step{"wait": ".panel"}, step{"shot": "15-dark"}),
		},
		{
			Name: "a phone", Viewport: 400,
			Query: map[string]string{"width": "352", "tool": "show_bookings", "args": week},
			Steps: append(slices.Clone(chartOnly), step{"click": ".stay", "text": "Emma"}, step{"wait": ".panel"}, step{"shot": "16-phone"}),
		},
		{
			// The app's own colours and font, light and dark.
			Name:  "an app's colours, light",
			Query: map[string]string{"styles": "1", "tool": "show_bookings", "args": week},
			Steps: append(slices.Clone(chartOnly), step{"shot": "17-app-colours-light"}),
		},
		{
			Name: "an app's colours, dark", Dark: true,
			Query: map[string]string{"styles": "1", "theme": "dark", "tool": "preview_booking_dates_change", "args": arguments(map[string]any{"booking_id": hannah, "new_arrival": "2027-01-12", "new_departure": "2027-01-15"})},
			Steps: []step{{"wait": "button.primary"}, {"snap": "card"}, {"shot": "18-app-colours-dark"}},
		},
	}

	planPath := filepath.Join(t.TempDir(), "plan.json")
	encodedPlan, err := json.Marshal(map[string]any{"scenes": scenes})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, encodedPlan, 0o600); err != nil {
		t.Fatal(err)
	}

	// --- run it --------------------------------------------------------------------
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, node, filepath.Join("testdata", "view-driver.mjs"), chrome, server.URL, planPath, os.Getenv("VIEW_SHOTS"))
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("driving the browser: %v\n%s", err, output)
	}

	type snap struct {
		Text          string   `json:"text"`
		Buttons       []string `json:"buttons"`
		Rooms         []string `json:"rooms"`
		Days          []string `json:"days"`
		Strip         []string `json:"strip"`
		Focus         string   `json:"focus"`
		Theme         string   `json:"theme"`
		Background    string   `json:"background"`
		Font          string   `json:"font"`
		FrameHeight   int      `json:"frameHeight"`
		ContentHeight int      `json:"contentHeight"`
		ContentWidth  int      `json:"contentWidth"`
		FrameWidth    int      `json:"frameWidth"`
		Stays         []struct {
			Label, Column, Row, Pressed, Classes string
		} `json:"stays"`
	}
	var report struct {
		Scenes map[string]struct {
			Snaps    map[string]snap `json:"snaps"`
			Problems []string        `json:"problems"`
			Failed   string          `json:"failed"`
			Messages []struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			} `json:"messages"`
		} `json:"scenes"`
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatalf("the driver's report is not JSON: %v\n%s", err, output)
	}

	// No scene may fail, throw an exception, or be stopped by the content
	// security policy.
	for _, sc := range scenes {
		got, ran := report.Scenes[sc.Name]
		switch {
		case !ran:
			t.Errorf("scene %q did not run", sc.Name)
		case got.Failed != "":
			t.Errorf("scene %q: %s\nthe browser reported: %s", sc.Name, got.Failed, strings.Join(got.Problems, "; "))
		case len(got.Problems) > 0:
			t.Errorf("scene %q: the browser reported: %s", sc.Name, strings.Join(got.Problems, "; "))
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	// sent returns the texts the page sent the app with one method.
	sent := func(sceneName, method string) []string {
		var texts []string
		for _, message := range report.Scenes[sceneName].Messages {
			if message.Method == method {
				texts = append(texts, string(message.Params))
			}
		}
		return texts
	}
	stay := func(shot snap, guest string) (column, row, classes string) {
		for _, bar := range shot.Stays {
			if strings.HasPrefix(bar.Label, guest) {
				return bar.Column, bar.Row, bar.Classes
			}
		}
		t.Errorf("the chart has no stay for %s: %+v", guest, shot.Stays)
		return "", "", ""
	}

	t.Run("a stay that runs past the period meets the edge of the chart", func(t *testing.T) {
		week := report.Scenes["a week"].Snaps["chart"]
		wantEqual(t, "number of nights across", len(week.Days), 7)
		// Noah arrives on the last night shown and stays on.
		column, _, classes := stay(week, "Noah Turner")
		wantEqual(t, "Noah's nights in the period", column, "8 / span 1")
		wantContains(t, classes, "runs-on")
		// Looking at a preview changes nothing.
		wantContains(t, report.Scenes["a week"].Snaps["preview"].Text, "Confirm change")
		wantEqual(t, "tool calls from the page", len(sent("a week", "tools/call")), 1)
	})

	t.Run("the chart", func(t *testing.T) {
		chart := report.Scenes["chart"].Snaps["chart"]
		wantContains(t, chart.Text, "Harbor House")
		wantContains(t, chart.Text, "9–18 January 2027")
		wantEqual(t, "rooms, in Beds24's order", strings.Join(chart.Rooms, "; "), "Sea view apartment; Garden studio")
		wantEqual(t, "number of nights across", len(chart.Days), 10)
		wantEqual(t, "first night", chart.Days[0], "Sat 9")
		// Column 1 is the room's name, so the night of the 9th is column 2.
		// Emma has the 10th to the 13th: four nights from column 3.
		column, row, _ := stay(chart, "Emma Smith")
		wantEqual(t, "Emma's nights", column, "3 / span 4")
		wantEqual(t, "Emma's row", row, "2")
		// Noah follows on the 15th, in the same room and so the same row.
		column, row, _ = stay(chart, "Noah Turner")
		wantEqual(t, "Noah's nights", column, "8 / span 3")
		wantEqual(t, "Noah's row", row, "2")
		// Hannah is on request: drawn as an outline.
		_, _, classes := stay(chart, "Hannah Reed")
		wantContains(t, classes, "request")
		// A name is text. The guest who wrote markup into it is shown with
		// every character, and nothing in it took effect.
		wantContains(t, chart.Text, `<img src=x onerror="document.title='hacked'"> <b>Bold</b>`)
		// The frame is as tall as the page: nothing cut off, nothing empty.
		if chart.FrameHeight < chart.ContentHeight || chart.FrameHeight > chart.ContentHeight+2 {
			t.Errorf("the frame is %d px tall and the page %d px", chart.FrameHeight, chart.ContentHeight)
		}
		wantContains(t, chart.Text, "Unofficial demo by Slip Road. Not affiliated with Beds24.")
	})

	t.Run("one more night, from the chart", func(t *testing.T) {
		panel := report.Scenes["chart"].Snaps["panel"]
		wantContains(t, panel.Text, "Sea view apartment at Harbor House")
		wantContains(t, panel.Text, "10–14 January 2027, 4 nights, 2 adults")
		wantContains(t, panel.Text, "Confirmed. Booked directly.")
		wantEqual(t, "buttons under the selected stay", strings.Join(panel.Buttons[len(panel.Buttons)-1:], ""), "Extend by one night")
		// Drawing the chart again replaces every element. The keyboard focus
		// must come out of that on the stay that was pressed, and after the
		// next press inside the panel, where the preview has appeared.
		wantContains(t, panel.Focus, "stay")
		wantContains(t, panel.Focus, "Emma Smith")
		wantContains(t, report.Scenes["chart"].Snaps["preview"].Focus, "panel")

		preview := report.Scenes["chart"].Snaps["preview"]
		wantEqual(t, "the nights of the change", strings.Join(preview.Strip, ", "), "kept 10, kept 11, kept 12, kept 13, added 14")
		wantContains(t, preview.Text, "10–15 January 2027, 5 nights")
		wantContains(t, preview.Text, "Adds the night of 14 January.")
		wantContains(t, preview.Text, "The price stays at 480.00 USD.")
		wantContains(t, preview.Text, "This preview is valid until")

		done := report.Scenes["chart"].Snaps["done"]
		wantContains(t, done.Text, "Change made in Beds24.")
		wantContains(t, done.Text, "The stay is now 10–15 January 2027, 5 nights.")
		// The bar in the chart has grown by the night of the 14th.
		column, _, _ := stay(done, "Emma Smith")
		wantEqual(t, "Emma's nights afterwards", column, "3 / span 5")
		// And the booking really changed, once.
		emma, _ := h.fake.Booking(ownerA, h.emma)
		wantEqual(t, "Emma's departure in Beds24", emma.Departure, "2027-01-15")
		// The assistant is told, so that its next answer is not out of date.
		told := strings.Join(sent("chart", "ui/update-model-context"), "\n")
		wantContains(t, told, "now runs from 2027-01-10 to 2027-01-15 (5 nights)")
	})

	t.Run("a change of dates the assistant previewed", func(t *testing.T) {
		card := report.Scenes["dates card"].Snaps["card"]
		wantContains(t, card.Text, "Change of dates")
		wantContains(t, card.Text, "Noah Turner, Sea view apartment at Harbor House")
		wantEqual(t, "the nights of the change", strings.Join(card.Strip, ", "), "removed 15, kept 16, kept 17, added 18, added 19")
		wantContains(t, card.Text, "Adds the nights of 18 and 19 January. Takes away the night of 15 January.")
		wantEqual(t, "buttons", strings.Join(card.Buttons, "; "), "Confirm change")
		noah, _ := h.fake.Booking(ownerA, h.noah)
		wantEqual(t, "Noah's arrival in Beds24", noah.Arrival, "2027-01-16")
		wantEqual(t, "Noah's departure in Beds24", noah.Departure, "2027-01-20")
		wantContains(t, report.Scenes["dates card"].Snaps["done"].Text, "The stay is now 16–20 January 2027, 4 nights.")
	})

	t.Run("a note the assistant previewed", func(t *testing.T) {
		card := report.Scenes["note card"].Snaps["card"]
		wantContains(t, card.Text, "Late arrival, around 10 PM.\nKey is in the lockbox.")
		olivia, _ := h.fake.Booking(ownerA, h.olivia)
		wantEqual(t, "Olivia's notes in Beds24", olivia.Notes, "Late arrival, around 10 PM.\nKey is in the lockbox.")
		wantContains(t, report.Scenes["note card"].Snaps["done"].Text, "Guests do not see staff notes.")
	})

	t.Run("a change that cannot be made offers no button", func(t *testing.T) {
		card := report.Scenes["a change that cannot be made"].Snaps["card"]
		// In words for a person: the reason, and the nights by their dates.
		wantContains(t, card.Text, "This change cannot be made. Garden studio is booked by another guest on 13 and 14 January.")
		wantEqual(t, "the nights of the change", strings.Join(card.Strip, ", "), "kept 10, kept 11, added 12, blocked 13, blocked 14")
		wantEqual(t, "number of buttons", len(card.Buttons), 0)
		olivia, _ := h.fake.Booking(ownerA, h.olivia)
		wantEqual(t, "Olivia's departure in Beds24", olivia.Departure, "2027-01-12")
	})

	t.Run("a change the assistant already made is not made twice", func(t *testing.T) {
		refused := report.Scenes["already confirmed elsewhere"].Snaps["refused"]
		wantContains(t, refused.Text, "This change was already confirmed, so nothing more was changed.")
		teaNow, _ := h.fake.Booking(ownerA, hannah)
		wantEqual(t, "Hannah's notes in Beds24", teaNow.Notes, "Asked for a cot.")
	})

	t.Run("an expired preview offers no button", func(t *testing.T) {
		card := report.Scenes["a preview that has expired"].Snaps["card"]
		wantEqual(t, "number of buttons", len(card.Buttons), 0)
	})

	t.Run("an app that will not act for the page is told apart from one that failed", func(t *testing.T) {
		// The button is there in every app: what an app reports about itself
		// is not relied on. An app that does not pass tool calls on is a
		// certain no, and the page says how to go on.
		none := report.Scenes["an app that calls no tools for a page"]
		wantEqual(t, "buttons before the press", strings.Join(none.Snaps["card"].Buttons, "; "), "Confirm change")
		wantContains(t, none.Snaps["refused"].Text, "This app does not let the view make changes, so nothing was changed.")
		wantEqual(t, "buttons after the press", len(none.Snaps["refused"].Buttons), 0)

		// An app that failed on the way may have reached the connector. The
		// page must not say that nothing happened.
		broken := report.Scenes["an app that fails on the way"].Snaps["refused"]
		wantContains(t, broken.Text, "Look at the booking before trying again.")
		wantContains(t, broken.Text, "The app said: “Upstream request failed”")
		if strings.Contains(broken.Text, "nothing was changed") {
			t.Errorf("after a failed call the page claims nothing was changed: %s", broken.Text)
		}

		// The page never writes into the conversation on the person's behalf.
		for _, sc := range scenes {
			if got := sent(sc.Name, "ui/message"); len(got) != 0 {
				t.Errorf("scene %q: the page sent a chat message: %v", sc.Name, got)
			}
		}
		// Neither of the two scenes added the note.
		teaNow, _ := h.fake.Booking(ownerA, hannah)
		wantEqual(t, "Hannah's notes in Beds24", teaNow.Notes, "Asked for a cot.")
	})

	t.Run("a view without a result asks before it fetches", func(t *testing.T) {
		again := report.Scenes["opened again without a result"]
		wantContains(t, again.Snaps["asked"].Text, "are not loaded.")
		wantEqual(t, "buttons", strings.Join(again.Snaps["asked"].Buttons, "; "), "Load these bookings")
		// Exactly one fetch, and only after the press.
		wantEqual(t, "tool calls from the page", len(sent("opened again without a result", "tools/call")), 1)
		wantContains(t, again.Snaps["chart"].Text, "Harbor House")
	})

	t.Run("edges", func(t *testing.T) {
		empty := report.Scenes["an empty period"].Snaps["chart"]
		wantContains(t, empty.Text, "No bookings in this period.")
		wantEqual(t, "rooms of an empty period", len(empty.Rooms), 2)
		wantEqual(t, "first night of March", empty.Days[0], "Mar 1")

		wantContains(t, report.Scenes["a refused request"].Snaps["problem"].Text, "is before first_night")

		long := report.Scenes["the longest period"].Snaps["chart"]
		wantEqual(t, "nights across", len(long.Days), 92)
		// The chart is wider than the frame and scrolls inside it; the page
		// itself must not grow sideways.
		if long.ContentWidth > long.FrameWidth {
			t.Errorf("with 92 nights the page is %d px wide in a frame of %d px", long.ContentWidth, long.FrameWidth)
		}

		phone := report.Scenes["a phone"].Snaps["chart"]
		if phone.ContentWidth > phone.FrameWidth {
			t.Errorf("on a phone the page is %d px wide in a frame of %d px", phone.ContentWidth, phone.FrameWidth)
		}
	})

	t.Run("the page takes the app's theme", func(t *testing.T) {
		light := report.Scenes["chart"].Snaps["chart"]
		dark := report.Scenes["dark"].Snaps["chart"]
		wantEqual(t, "theme", dark.Theme, "dark")
		wantEqual(t, "background without app colours, light", light.Background, "rgb(255, 255, 255)")
		wantEqual(t, "background without app colours, dark", dark.Background, "rgb(35, 31, 32)")

		// With the app's own colours and font, the page uses those.
		ownLight := report.Scenes["an app's colours, light"].Snaps["chart"]
		wantEqual(t, "background with app colours, light", ownLight.Background, "rgb(250, 249, 245)")
		wantContains(t, ownLight.Font, "Georgia")
		ownDark := report.Scenes["an app's colours, dark"].Snaps["card"]
		wantEqual(t, "background with app colours, dark", ownDark.Background, "rgb(38, 38, 36)")
	})

	// Across all scenes the stand-in recorded exactly the writes a person
	// confirmed: Emma's night, Noah's dates, Olivia's note, and Hannah's note
	// (made by the "assistant" in the scene where the person came second).
	wantEqual(t, "writes to Beds24", h.fake.Writes(), 4)
}

// findChrome returns the path of a Chrome or Chromium to drive.
func findChrome(t *testing.T) string {
	t.Helper()
	candidates := []string{
		os.Getenv("CHROME"),
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if path, err := exec.LookPath(name); err == nil {
			candidates = append(candidates, path)
		}
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	t.Fatal("no Chrome found; set CHROME to its path")
	return ""
}
