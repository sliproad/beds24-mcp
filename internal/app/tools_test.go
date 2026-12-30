package app_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/sliproad/beds24-mcp/internal/beds24test"
)

// TestToolListMeetsTheDirectoryRules checks what an app sees when it asks
// which tools exist. Claude's and ChatGPT's directories both review these
// fields, and the demo spec lists them: a title on every tool, readOnlyHint
// on reads, destructiveHint only on writes that change existing data, and
// openWorldHint set explicitly everywhere.
func TestToolListMeetsTheDirectoryRules(t *testing.T) {
	h := newHarness(t)
	s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)

	listed, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	type expectation struct{ readOnly, destructive, openWorld bool }
	want := map[string]expectation{
		"list_properties":              {readOnly: true},
		"get_availability":             {readOnly: true},
		"list_arrivals_departures":     {readOnly: true},
		"get_booking":                  {readOnly: true},
		"search_bookings":              {readOnly: true},
		"show_bookings":                {readOnly: true},
		"preview_booking_dates_change": {readOnly: true},
		"preview_booking_note":         {readOnly: true},
		"update_booking_dates":         {destructive: true, openWorld: true},
		"add_booking_note":             {}, // a write, but one that only adds
	}
	wantEqual(t, "number of tools", len(listed.Tools), len(want))

	for _, tool := range listed.Tools {
		expected, known := want[tool.Name]
		if !known {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		if len(tool.Name) > 64 {
			t.Errorf("%s: name is longer than 64 characters", tool.Name)
		}
		if tool.Title == "" || tool.Description == "" {
			t.Errorf("%s: title and description are required", tool.Name)
		}
		a := tool.Annotations
		if a == nil || a.DestructiveHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s: every hint must be set explicitly, got %+v", tool.Name, a)
			continue
		}
		wantEqual(t, tool.Name+" readOnlyHint", a.ReadOnlyHint, expected.readOnly)
		wantEqual(t, tool.Name+" destructiveHint", *a.DestructiveHint, expected.destructive)
		wantEqual(t, tool.Name+" openWorldHint", *a.OpenWorldHint, expected.openWorld)
		if tool.InputSchema == nil || tool.OutputSchema == nil {
			t.Errorf("%s: input and output schemas are required", tool.Name)
		}
	}
}

// TestReadTools runs each read tool against the seeded account and checks
// the answers a hotelier would care about.
func TestReadTools(t *testing.T) {
	h := newHarness(t)
	s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)

	t.Run("list_properties", func(t *testing.T) {
		out := h.mustCall(s, "list_properties", nil)
		properties := out["properties"].([]any)
		wantEqual(t, "number of properties", len(properties), 1)
		villa := properties[0].(map[string]any)
		wantEqual(t, "name", villa["name"], any("Harbor House"))
		wantEqual(t, "number of rooms", len(villa["rooms"].([]any)), 2)
	})

	t.Run("get_availability", func(t *testing.T) {
		out := h.mustCall(s, "get_availability", map[string]any{
			"first_night": "2027-01-10", "last_night": "2027-01-20", "room_id": 111,
		})
		wantEqual(t, "nights checked", out["nights"], any(float64(11)))
		room := out["rooms"].([]any)[0].(map[string]any)
		wantEqual(t, "room", room["room"], any("Sea view apartment"))
		wantEqual(t, "free_every_night", room["free_every_night"], any(false))
		// Emma has 10-13, Noah 15-17. Free: the 14th, and the 18th to 20th.
		wantEqual(t, "free_nights", room["free_nights"], any(float64(4)))
		periods := room["free_periods"].([]any)
		wantEqual(t, "number of free periods", len(periods), 2)
		first := periods[0].(map[string]any)
		wantEqual(t, "first free period starts", first["first_night"], any("2027-01-14"))
		wantEqual(t, "first free period ends", first["last_night"], any("2027-01-14"))
		second := periods[1].(map[string]any)
		wantEqual(t, "second free period starts", second["first_night"], any("2027-01-18"))
		wantEqual(t, "second free period nights", second["nights"], any(float64(3)))
		// The nights that are not free come with the reason.
		wantEqual(t, "unavailable periods", describePeriods(room["unavailable_periods"]),
			"2027-01-10..2027-01-13 booked; 2027-01-15..2027-01-17 booked")
	})

	t.Run("get_availability tells booked from closed from unknown", func(t *testing.T) {
		// The garden studio: Olivia has the 10th and 11th. The owner has then
		// closed the 14th to the 16th in the Beds24 calendar. The request
		// starts on the 7th, two days before "today" (the 9th).
		h.fake.CloseForSale(ownerA, 112, "2027-01-14", "2027-01-16")
		out := h.mustCall(s, "get_availability", map[string]any{
			"first_night": "2027-01-07", "last_night": "2027-01-17", "room_id": 112,
		})
		room := out["rooms"].([]any)[0].(map[string]any)
		wantEqual(t, "free periods", describePeriods(room["free_periods"]),
			"2027-01-09..2027-01-09; 2027-01-12..2027-01-13; 2027-01-17..2027-01-17")
		wantEqual(t, "unavailable periods", describePeriods(room["unavailable_periods"]),
			"2027-01-07..2027-01-08 no_data; 2027-01-10..2027-01-11 booked; 2027-01-14..2027-01-16 closed")
		wantEqual(t, "free_nights", room["free_nights"], any(float64(4)))
		wantEqual(t, "free_every_night", room["free_every_night"], any(false))
	})

	t.Run("get_availability does not ask why when every night is free", func(t *testing.T) {
		before := len(h.fake.Calls())
		out := h.mustCall(s, "get_availability", map[string]any{"first_night": "2027-02-01", "last_night": "2027-02-07"})
		for _, entry := range out["rooms"].([]any) {
			wantEqual(t, "free_every_night", entry.(map[string]any)["free_every_night"], any(true))
		}
		for _, call := range h.fake.Calls()[before:] {
			if strings.Contains(call, "unitBookings") {
				t.Error("the occupancy request was made although no night needed explaining")
			}
		}
	})

	t.Run("list_arrivals_departures", func(t *testing.T) {
		arriving := h.mustCall(s, "list_arrivals_departures", map[string]any{"date": "2027-01-10"})
		wantEqual(t, "arrivals on the 10th", len(arriving["arrivals"].([]any)), 2)
		wantEqual(t, "departures on the 10th", len(arriving["departures"].([]any)), 0)

		leaving := h.mustCall(s, "list_arrivals_departures", map[string]any{"date": "2027-01-14"})
		departures := leaving["departures"].([]any)
		wantEqual(t, "departures on the 14th", len(departures), 1)
		wantEqual(t, "who leaves", departures[0].(map[string]any)["guest_name"], any("Emma Smith"))
	})

	t.Run("get_booking", func(t *testing.T) {
		result := h.callTool(s, "get_booking", map[string]any{"booking_id": h.emma})
		if result.IsError {
			t.Fatalf("get_booking failed: %s", text(result))
		}
		booking := structured(t, result)
		wantEqual(t, "guest_name", booking["guest_name"], any("Emma Smith"))
		wantEqual(t, "nights", booking["nights"], any(float64(4)))
		// Ids are resolved to names a person recognises.
		wantEqual(t, "property", booking["property"], any("Harbor House"))
		wantEqual(t, "room", booking["room"], any("Sea view apartment"))
		wantEqual(t, "currency", booking["currency"], any("USD"))
		wantEqual(t, "guest_comments", booking["guest_comments"], any("We land late, around 10 PM."))
		// This connection may not see prices (the invite code has no
		// bookings-financial permission). The price must then be absent, not
		// zero: "price: 0" would tell the person the stay is free.
		if price, present := booking["price"]; present {
			t.Errorf("a price was reported without permission to see prices: %v", price)
		}
		// Data the connector has no use for is not passed on, even though
		// Beds24 sent it.
		if strings.Contains(text(result)+toText(booking), "example.invalid") {
			t.Error("the guest's e-mail address was passed on to the assistant")
		}
	})

	t.Run("get_booking shows the price when the invite code allows it", func(t *testing.T) {
		withPrices := h.fake.InviteCode(ownerA, append(slices.Clone(beds24test.AllScopes), beds24test.Financial)...)
		priced := h.mcpSession(h.connect(withPrices).Access)
		booking := h.mustCall(priced, "get_booking", map[string]any{"booking_id": h.emma})
		wantEqual(t, "price", booking["price"], any(float64(480)))
	})

	t.Run("get_booking for a stay that has ended", func(t *testing.T) {
		// Beds24 returns "upcoming bookings only" by default. Looking up a
		// booking by id has to find past stays too.
		past := h.fake.AddBooking(ownerA, beds24test.Booking{RoomID: 112, Arrival: "2026-12-01", Departure: "2026-12-05", FirstName: "Ethan", LastName: "Walker"})
		booking := h.mustCall(s, "get_booking", map[string]any{"booking_id": past})
		wantEqual(t, "guest_name", booking["guest_name"], any("Ethan Walker"))
	})

	t.Run("search_bookings", func(t *testing.T) {
		byName := h.mustCall(s, "search_bookings", map[string]any{"guest_name": "smith"})
		wantEqual(t, "found by name", byName["returned"], any(float64(1)))

		byDate := h.mustCall(s, "search_bookings", map[string]any{"arrival_from": "2027-01-10", "arrival_to": "2027-01-10"})
		wantEqual(t, "arriving on the 10th", byDate["returned"], any(float64(2)))

		limited := h.mustCall(s, "search_bookings", map[string]any{"limit": 1})
		wantEqual(t, "returned with limit 1", limited["returned"], any(float64(1)))
		wantEqual(t, "more_available", limited["more_available"], any(true))
	})

	t.Run("search_bookings finds a guest who is in the house", func(t *testing.T) {
		// Daniel arrived two days ago and leaves tomorrow. Left to itself,
		// Beds24 lists "upcoming" bookings and leaves him out; the front
		// desk asking for "the Brooks booking" must still find him.
		h.fake.AddBooking(ownerA, beds24test.Booking{RoomID: 112, Arrival: "2027-01-07", Departure: "2027-01-10", FirstName: "Daniel", LastName: "Brooks"})
		// A stay that ended last week is not "current or upcoming".
		h.fake.AddBooking(ownerA, beds24test.Booking{RoomID: 112, Arrival: "2026-12-28", Departure: "2027-01-02", FirstName: "Daniel", LastName: "Brooks"})

		found := h.mustCall(s, "search_bookings", map[string]any{"guest_name": "Brooks"})
		wantEqual(t, "current stays found", found["returned"], any(float64(1)))
		wantEqual(t, "arrival of the stay found", found["bookings"].([]any)[0].(map[string]any)["arrival"], any("2027-01-07"))
		// The answer says which period it covers, so "nothing found" is not
		// mistaken for "never stayed here".
		wantContains(t, found["note"].(string), "departure on 2027-01-08 or later")

		// With dates, the earlier stay is found and no note is needed.
		earlier := h.mustCall(s, "search_bookings", map[string]any{"guest_name": "Brooks", "departure_to": "2027-01-05"})
		wantEqual(t, "earlier stays found", earlier["returned"], any(float64(1)))
		if note, present := earlier["note"]; present {
			t.Errorf("a search with dates carried a note about the default period: %v", note)
		}
	})

	t.Run("show_bookings lists every stay with a night in the period", func(t *testing.T) {
		// Its own server, so that the bookings other subtests add do not
		// change what this one counts.
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)

		// A stay that began before "today" (the 9th) and runs into the
		// period. Left to itself, Beds24 lists only guests who have not
		// arrived yet and would leave this one out.
		hannah := h.fake.AddBooking(ownerA, beds24test.Booking{RoomID: 112, Arrival: "2027-01-08", Departure: "2027-01-10", FirstName: "Hannah", LastName: "Reed"})
		// A cancelled stay in the middle of the period must not show up.
		h.fake.AddBooking(ownerA, beds24test.Booking{RoomID: 112, Arrival: "2027-01-12", Departure: "2027-01-13", FirstName: "Nora", LastName: "Foster", Status: "cancelled"})

		// Nights of the 9th to the 14th. Hannah has the 9th, Olivia the 10th and
		// 11th, Emma the 10th to the 13th. Noah arrives on the 15th: outside.
		// Olivia and Emma arrive on the same day and are ordered by room name.
		out := h.mustCall(s, "show_bookings", map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-14"})
		wantEqual(t, "nights", out["nights"], any(float64(6)))
		wantEqual(t, "guests, in order of arrival", guestNames(out["bookings"]), "Hannah Reed; Olivia Brown; Emma Smith")
		wantEqual(t, "returned", out["returned"], any(float64(3)))
		wantEqual(t, "more_available", out["more_available"], any(false))
		first := out["bookings"].([]any)[0].(map[string]any)
		wantEqual(t, "id of the first booking", first["booking_id"], any(float64(hannah)))
		wantEqual(t, "its room", first["room"], any("Garden studio"))
		wantEqual(t, "its property", first["property"], any("Harbor House"))

		// The day a guest leaves is not a night of the stay: on the night of
		// the 12th Olivia, who leaves that morning, is gone and Emma is still in.
		oneNight := h.mustCall(s, "show_bookings", map[string]any{"first_night": "2027-01-12", "last_night": "2027-01-12"})
		wantEqual(t, "guests on the night of the 12th", guestNames(oneNight["bookings"]), "Emma Smith")

		// A period nobody has booked is an empty list, not an error.
		empty := h.mustCall(s, "show_bookings", map[string]any{"first_night": "2027-03-01", "last_night": "2027-03-07"})
		wantEqual(t, "bookings in an empty week", len(empty["bookings"].([]any)), 0)

		// The id of a property in somebody else's account finds nothing.
		elsewhere := h.mustCall(s, "show_bookings", map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-14", "property_id": 22})
		wantEqual(t, "bookings at a property of another account", len(elsewhere["bookings"].([]any)), 0)

		calls := len(h.fake.Calls())
		refusal := h.mustRefuse(s, "show_bookings", map[string]any{"first_night": "2027-01-14", "last_night": "2027-01-09"})
		wantContains(t, refusal, "is before first_night")
		refusal = h.mustRefuse(s, "show_bookings", map[string]any{"first_night": "2027-01-01", "last_night": "2027-12-31"})
		wantContains(t, refusal, "at most 92 nights")
		wantEqual(t, "calls to Beds24 for invalid input", len(h.fake.Calls()), calls)
	})

	t.Run("list_arrivals_departures includes guests who are leaving today", func(t *testing.T) {
		// Same trap as above: someone leaving today arrived in the past.
		h.fake.AddBooking(ownerA, beds24test.Booking{RoomID: 111, Arrival: "2027-01-06", Departure: "2027-01-09", FirstName: "Grace", LastName: "Miller"})
		today := h.mustCall(s, "list_arrivals_departures", map[string]any{"date": "2027-01-09"})
		departures := today["departures"].([]any)
		wantEqual(t, "departures today", len(departures), 1)
		wantEqual(t, "who leaves today", departures[0].(map[string]any)["guest_name"], any("Grace Miller"))
	})

	t.Run("bad input is explained, not passed on", func(t *testing.T) {
		calls := len(h.fake.Calls())
		refusal := h.mustRefuse(s, "get_availability", map[string]any{"first_night": "10 Jan", "last_night": "2027-01-12"})
		wantContains(t, refusal, "must be a date written as YYYY-MM-DD")
		refusal = h.mustRefuse(s, "search_bookings", map[string]any{"status": "paid"})
		wantContains(t, refusal, "status must be one of")
		// An argument the tool does not have is rejected by its schema.
		h.mustRefuse(s, "get_booking", map[string]any{"booking_id": h.emma, "include_email": true})
		wantEqual(t, "calls to Beds24 for invalid input", len(h.fake.Calls()), calls)
	})
}

// TestSecondAccountCannotSeeTheFirst is the proof the demo spec asks for
// with "two test accounts per vendor": a second account connects without
// help and cannot reach the first account's data, by any tool.
func TestSecondAccountCannotSeeTheFirst(t *testing.T) {
	h := newHarness(t)
	a := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
	b := h.mcpSession(h.connect(h.fake.InviteCode(ownerB)).Access)

	// Each account sees its own property and nothing else.
	wantContains(t, toText(h.mustCall(a, "list_properties", nil)), "Harbor House")
	hotel := toText(h.mustCall(b, "list_properties", nil))
	wantContains(t, hotel, "Hotel Hudson")
	if strings.Contains(hotel, "Harbor House") {
		t.Error("account B can see account A's property")
	}

	// B knows the id of A's booking (say it leaked) and tries every tool
	// that takes one.
	refusal := h.mustRefuse(b, "get_booking", map[string]any{"booking_id": h.emma})
	wantContains(t, refusal, "There is no booking")
	h.mustRefuse(b, "preview_booking_dates_change", map[string]any{"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15"})
	h.mustRefuse(b, "preview_booking_note", map[string]any{"booking_id": h.emma, "note": "hello"})

	// Searching for A's guest finds nothing in B.
	found := h.mustCall(b, "search_bookings", map[string]any{"guest_name": "Smith"})
	wantEqual(t, "A's guest found from B", found["returned"], any(float64(0)))

	// The same days, seen from each account, hold only that account's guests.
	days := map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-20"}
	wantEqual(t, "guests A sees in the period", guestNames(h.mustCall(a, "show_bookings", days)["bookings"]), "Olivia Brown; Emma Smith; Noah Turner")
	wantEqual(t, "guests B sees in the period", guestNames(h.mustCall(b, "show_bookings", days)["bookings"]), "Chloe Young")

	// A confirmation token previewed by A is worthless to B, even for B's
	// own booking with the same dates.
	preview := h.mustCall(a, "preview_booking_dates_change", map[string]any{"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15"})
	h.mustRefuse(b, "update_booking_dates", map[string]any{
		"booking_id": h.chloe, "new_arrival": "2027-01-10", "new_departure": "2027-01-15",
		"confirmation_token": preview["confirmation_token"],
	})
	wantEqual(t, "writes", h.fake.Writes(), 0)
}

// TestBeds24ProblemsAreExplained checks that trouble on Beds24's side reaches
// the assistant as a sentence it can act on.
func TestBeds24ProblemsAreExplained(t *testing.T) {
	t.Run("an expired Beds24 token is renewed without anyone noticing", func(t *testing.T) {
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		h.fake.ExpireAccessTokens()
		out := h.mustCall(s, "search_bookings", map[string]any{"guest_name": "Brown"})
		wantEqual(t, "found after renewal", out["returned"], any(float64(1)))
	})

	t.Run("Beds24 switches API access off for the account", func(t *testing.T) {
		// This happened to the trial account this connector was built with.
		// Beds24 then answers every token request with 403 and a sentence.
		notApproved := func(r *http.Request) *http.Response {
			if strings.Contains(r.URL.Path, "/authentication/") {
				return beds24test.Response(http.StatusForbidden, `{"success":false,"type":"error","code":403,"error":"API access becomes available once the account has been approved. Contact support to ask for approval"}`, nil)
			}
			return nil
		}
		h := newHarness(t)
		connected := h.connect(h.fake.InviteCode(ownerA))
		s := h.mcpSession(connected.Access)
		h.mustCall(s, "list_properties", nil) // works while access is on

		h.fake.ExpireAccessTokens()
		h.fake.Intercept = notApproved
		refusal := h.mustRefuse(s, "search_bookings", nil)
		// The assistant gets Beds24's own reason ...
		wantContains(t, refusal, "API access becomes available once the account has been approved")
		// ... and is not told to connect again, which would not help.
		if strings.Contains(refusal, "connect it again") || strings.Contains(refusal, "new Beds24 invite code") {
			t.Errorf("the advice is to reconnect, which cannot fix this: %s", refusal)
		}

		// Someone trying to connect meanwhile sees the same reason on the
		// page, not a complaint about their invite code.
		_, challenge := pkce()
		clientID := h.registerApp(appCallback)
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		page := h.submitConnectPage(ticket, h.fake.InviteCode(ownerA))
		wantEqual(t, "status of the connect page", page.Code, http.StatusBadRequest)
		wantContains(t, page.Body.String(), "API access becomes available once the account has been approved")
		if strings.Contains(page.Body.String(), "did not accept that invite code") {
			t.Error("the connect page blames the invite code")
		}

		// Beds24 approves the account. The connection made before is still
		// there and works again without anyone doing anything.
		h.fake.Intercept = nil
		found := h.mustCall(s, "search_bookings", map[string]any{"guest_name": "Brown"})
		wantEqual(t, "bookings found once access is back", found["returned"], any(float64(1)))
	})

	t.Run("rate limit", func(t *testing.T) {
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		h.fake.Intercept = func(r *http.Request) *http.Response {
			if strings.HasSuffix(r.URL.Path, "/bookings") {
				return beds24test.Response(http.StatusTooManyRequests, `{"success":false,"code":429,"error":"Credit limit exceeded"}`, map[string]string{"Retry-After": "30"})
			}
			return nil
		}
		refusal := h.mustRefuse(s, "search_bookings", nil)
		wantContains(t, refusal, "request limit for this account is used up")
		wantContains(t, refusal, "about 31 seconds")
	})

	t.Run("Beds24 is down", func(t *testing.T) {
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		h.fake.Intercept = func(r *http.Request) *http.Response {
			if strings.HasSuffix(r.URL.Path, "/properties") {
				return beds24test.Response(http.StatusBadGateway, `<html>bad gateway</html>`, nil)
			}
			return nil
		}
		refusal := h.mustRefuse(s, "list_properties", nil)
		wantContains(t, refusal, "Beds24 is having trouble right now (HTTP 502)")
	})
}

// guestNames writes the guests of a list of bookings from a tool result on
// one line, in the order they came, for example "Emma Smith; Olivia Brown".
func guestNames(v any) string {
	var names []string
	for _, entry := range v.([]any) {
		names = append(names, fmt.Sprint(entry.(map[string]any)["guest_name"]))
	}
	return strings.Join(names, "; ")
}

// describeConflicts writes the conflicts of a preview on one line, for
// example "2027-01-15 booked; 2027-01-16 booked".
func describeConflicts(v any) string {
	var parts []string
	for _, entry := range v.([]any) {
		conflict := entry.(map[string]any)
		parts = append(parts, fmt.Sprintf("%v %v", conflict["night"], conflict["reason"]))
	}
	return strings.Join(parts, "; ")
}

// describePeriods writes a list of periods from a tool result on one line,
// for example "2027-01-10..2027-01-13 booked; 2027-01-15..2027-01-17 booked".
func describePeriods(v any) string {
	var parts []string
	for _, entry := range v.([]any) {
		period := entry.(map[string]any)
		part := fmt.Sprintf("%v..%v", period["first_night"], period["last_night"])
		if reason, ok := period["reason"]; ok {
			part += fmt.Sprintf(" %v", reason)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}
