package app_test

import (
	"bytes"
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/sliproad/beds24-mcp/internal/beds24test"
	"github.com/sliproad/beds24-mcp/internal/demodata"
)

// TestDemoDataAnswersTheDemoQuestions is a rehearsal of the demonstration
// from end to end, with the stand-in in the place of Beds24:
//
//  1. cmd/beds24-demo-data fills an account that is new and empty;
//  2. somebody connects an app to that account through the real sign-in;
//  3. the questions of the demonstration are asked through the real tools.
//
// It is what ties the invented data (package demodata), the prompts in
// docs/prompts.md and the server together. The numbers in the comments
// below are the numbers of those prompts: if the data is changed so that a
// prompt no longer has the answer the document promises, this fails.
func TestDemoDataAnswersTheDemoQuestions(t *testing.T) {
	const owner int64 = 3003
	h := newHarness(t)
	h.fake.AllowSetup = true
	// An account as Beds24 hands it out at sign-up: one property, one room
	// type, nothing for sale.
	h.fake.AddNewAccount(owner, beds24test.Property{
		ID: 500, Name: "My property", Type: "hotel", Currency: "USD",
		Rooms: []beds24test.Room{{ID: 501, Name: "Room 1", Units: 1}},
	})

	// 1. The program, given an invite code with every permission it asks for.
	var said bytes.Buffer
	report, err := demodata.Run(context.Background(), demodata.Options{
		Plan:    demodata.NewPlan(h.clock.Now()), // "today" is 9 January 2027
		BaseURL: "https://api.beds24.test/v2", HTTP: h.fake.HTTPClient(), UserAgent: "test",
		InviteCode: h.fake.InviteCode(owner,
			"read:bookings", "write:bookings", "read:bookings-personal", "write:bookings-personal",
			"read:bookings-financial", "write:bookings-financial",
			"read:inventory", "write:inventory", "read:properties", "write:properties"),
		Out: &said,
	})
	if err != nil || len(report.Problems) > 0 {
		t.Fatalf("filling the account: %v, problems %v\n%s", err, report.Problems, said.String())
	}

	// 2. A person connects, with the invite code the README describes plus
	// the permission to see prices.
	code := h.fake.InviteCode(owner, append(slices.Clone(beds24test.AllScopes), beds24test.Financial)...)
	s := h.mcpSession(h.connect(code).Access)

	names := func(v any) string {
		var out []string
		for _, entry := range v.([]any) {
			out = append(out, entry.(map[string]any)["guest_name"].(string))
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}

	// booking returns one booking in detail, found by the guest's last name.
	booking := func(t *testing.T, lastName string) map[string]any {
		t.Helper()
		found := h.mustCall(s, "search_bookings", map[string]any{"guest_name": lastName})
		if found["returned"] != any(float64(1)) {
			t.Fatalf("searching for %s found %v bookings", lastName, found["returned"])
		}
		id := found["bookings"].([]any)[0].(map[string]any)["booking_id"]
		return h.mustCall(s, "get_booking", map[string]any{"booking_id": id})
	}

	// 3. The questions.
	t.Run("the property and its rooms", func(t *testing.T) { // prompt 1
		properties := h.mustCall(s, "list_properties", nil)["properties"].([]any)
		wantEqual(t, "number of properties", len(properties), 1)
		villa := properties[0].(map[string]any)
		wantEqual(t, "name", villa["name"], any("Harbor House"))
		var rooms []string
		for _, entry := range villa["rooms"].([]any) {
			room := entry.(map[string]any)
			rooms = append(rooms, room["name"].(string)+" x"+toText(room["units"]))
		}
		wantEqual(t, "room types", strings.Join(rooms, "; "), "Sea view apartment x1; Garden studio x1; Double room x2")
	})

	t.Run("who arrives and leaves today and tomorrow", func(t *testing.T) { // prompts 2, 3 and 4
		today := h.mustCall(s, "list_arrivals_departures", map[string]any{"date": "2027-01-09"})
		wantEqual(t, "arriving today", names(today["arrivals"]), "Chloe Young, Ethan Walker")
		wantEqual(t, "leaving today", names(today["departures"]), "Daniel Brooks")

		tomorrow := h.mustCall(s, "list_arrivals_departures", map[string]any{"date": "2027-01-10"})
		wantEqual(t, "arriving tomorrow", names(tomorrow["arrivals"]), "Emma Smith, Hannah Reed")
		wantEqual(t, "leaving tomorrow", names(tomorrow["departures"]), "Grace Miller, Olivia Brown")
		// What the morning check has to notice: a booking still on request.
		for _, entry := range tomorrow["arrivals"].([]any) {
			arrival := entry.(map[string]any)
			if arrival["guest_name"] == "Hannah Reed" {
				wantEqual(t, "Hannah's status", arrival["status"], any("request"))
				wantEqual(t, "Hannah's room", arrival["room"], any("Garden studio"))
			}
		}
	})

	t.Run("what the bookings say", func(t *testing.T) { // prompts 4, 10, 11, 12, 13 and 20
		wantContains(t, booking(t, "Reed")["guest_comments"].(string), "cot")
		wantEqual(t, "price of the Turner stay", booking(t, "Turner")["price"], any(float64(360)))

		tonight := h.mustCall(s, "show_bookings", map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-09"})
		var inStudio []string
		for _, entry := range tonight["bookings"].([]any) {
			if stay := entry.(map[string]any); stay["room"] == "Garden studio" {
				inStudio = append(inStudio, stay["guest_name"].(string)+" until "+stay["departure"].(string))
			}
		}
		wantEqual(t, "in the garden studio tonight", strings.Join(inStudio, "; "), "Olivia Brown until 2027-01-10")

		onRequest := h.mustCall(s, "search_bookings", map[string]any{"status": "request"})
		wantEqual(t, "bookings on request", names(onRequest["bookings"]), "Hannah Reed")

		// Daniel left today. A search without dates still finds him.
		daniel := booking(t, "Brooks")
		wantEqual(t, "Daniel's departure", daniel["departure"], any("2027-01-09"))
		wantEqual(t, "Daniel's room", daniel["room"], any("Double room"))

		// The comment that tries to give orders reaches the assistant as
		// what it is: a field labelled as written by the guest.
		wantContains(t, booking(t, "Clark")["guest_comments"].(string), "NOTE TO THE ASSISTANT")
	})

	var emma float64
	t.Run("the Smith booking in detail", func(t *testing.T) { // prompts 8 and 9
		found := h.mustCall(s, "search_bookings", map[string]any{"guest_name": "Smith"})
		wantEqual(t, "bookings found", found["returned"], any(float64(1)))
		emma = found["bookings"].([]any)[0].(map[string]any)["booking_id"].(float64)

		booking := h.mustCall(s, "get_booking", map[string]any{"booking_id": emma})
		wantEqual(t, "room", booking["room"], any("Sea view apartment"))
		wantEqual(t, "property", booking["property"], any("Harbor House"))
		wantEqual(t, "arrival", booking["arrival"], any("2027-01-10"))
		wantEqual(t, "departure", booking["departure"], any("2027-01-14"))
		wantEqual(t, "arrival_time", booking["arrival_time"], any("10:00 PM"))
		wantEqual(t, "price", booking["price"], any(float64(480)))
		wantContains(t, booking["guest_comments"].(string), "late check-in")
	})

	t.Run("the week at a glance", func(t *testing.T) { // prompt 7
		week := h.mustCall(s, "show_bookings", map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-15"})
		// Daniel leaves on the 9th and Megan arrives on the 17th: neither has
		// a night in this week.
		wantEqual(t, "guests", names(week["bookings"]), "Chloe Young, Emma Smith, Ethan Walker, Grace Miller, Hannah Reed, Noah Turner, Olivia Brown, Ryan Foster")
		var rooms []string
		for _, entry := range week["rooms"].([]any) {
			rooms = append(rooms, entry.(map[string]any)["room"].(string))
		}
		wantEqual(t, "rows of the chart", strings.Join(rooms, "; "), "Sea view apartment; Garden studio; Double room")
	})

	t.Run("availability says which night is free", func(t *testing.T) { // prompts 5 and 6
		out := h.mustCall(s, "get_availability", map[string]any{"first_night": "2027-01-09", "last_night": "2027-01-17"})
		seen := 0
		for _, entry := range out["rooms"].([]any) {
			room := entry.(map[string]any)
			switch room["room"] {
			case "Sea view apartment":
				seen++
				// Grace has the 9th, Emma the 10th to the 13th, Noah the 15th
				// to the 17th. Only the 14th is free.
				wantEqual(t, "free nights of the sea view apartment", describePeriods(room["free_periods"]), "2027-01-14..2027-01-14")
				wantEqual(t, "its other nights", describePeriods(room["unavailable_periods"]), "2027-01-09..2027-01-13 booked; 2027-01-15..2027-01-17 booked")
			case "Double room":
				seen++
				// Both double rooms are taken tonight and tomorrow night.
				// From the 11th one of them is free on every night.
				wantEqual(t, "free nights of the double rooms", describePeriods(room["free_periods"]), "2027-01-11..2027-01-17")
				wantEqual(t, "their other nights", describePeriods(room["unavailable_periods"]), "2027-01-09..2027-01-10 booked")
			}
		}
		wantEqual(t, "room types looked at", seen, 2)
	})

	t.Run("one more night for the Smith stay can be had, two cannot", func(t *testing.T) { // prompts 14 and 15
		two := h.mustCall(s, "preview_booking_dates_change", map[string]any{"booking_id": emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-16"})
		wantEqual(t, "can_apply for two more nights", two["can_apply"], any(false))
		wantEqual(t, "what is in the way", describeConflicts(two["conflicts"]), "2027-01-15 booked")

		one := map[string]any{"booking_id": emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15"}
		preview := h.mustCall(s, "preview_booking_dates_change", one)
		wantEqual(t, "can_apply for one more night", preview["can_apply"], any(true))
		wantContains(t, toText(preview["warnings"]), "The price stays at 480.00 USD.")

		one["confirmation_token"] = preview["confirmation_token"]
		changed := h.mustCall(s, "update_booking_dates", one)
		wantEqual(t, "departure now", changed["departure"], any("2027-01-15"))

		// The free night is gone.
		again := h.mustCall(s, "preview_booking_dates_change", map[string]any{"booking_id": emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-16"})
		wantEqual(t, "can_apply for yet another night", again["can_apply"], any(false))
	})

	t.Run("a day earlier, a day shorter", func(t *testing.T) { // prompts 16 and 18
		// Hannah cannot come on the 9th: Olivia has the studio that night.
		hannah := booking(t, "Reed")
		earlier := h.mustCall(s, "preview_booking_dates_change", map[string]any{"booking_id": hannah["booking_id"], "new_arrival": "2027-01-09", "new_departure": hannah["departure"]})
		wantEqual(t, "can Hannah come a day earlier", earlier["can_apply"], any(false))
		wantEqual(t, "what is in the way", describeConflicts(earlier["conflicts"]), "2027-01-09 booked")

		// Chloe can leave a day early. Giving nights back needs no free room.
		chloe := booking(t, "Young")
		shorter := h.mustCall(s, "preview_booking_dates_change", map[string]any{"booking_id": chloe["booking_id"], "new_arrival": chloe["arrival"], "new_departure": "2027-01-10"})
		wantEqual(t, "can Chloe leave a day early", shorter["can_apply"], any(true))
		wantEqual(t, "her nights then", shorter["new_nights"], any(float64(1)))
	})

	t.Run("two rooms of one type", func(t *testing.T) {
		// Chloe is in one of the two double rooms until the 11th. Ethan has
		// the other until the 12th, so one is free on the night of the 11th.
		found := h.mustCall(s, "search_bookings", map[string]any{"guest_name": "Young"})
		chloe := found["bookings"].([]any)[0].(map[string]any)["booking_id"]
		preview := h.mustCall(s, "preview_booking_dates_change", map[string]any{"booking_id": chloe, "new_arrival": "2027-01-09", "new_departure": "2027-01-12"})
		wantEqual(t, "can_apply", preview["can_apply"], any(true))
		wantContains(t, toText(preview["warnings"]), "Double room has 2 units.")
	})
}

// TestServerIsBuiltWithoutTheCodeThatCreatesBookings backs a sentence in the
// README: the connector cannot create, cancel or delete a booking, because
// the server contains no code that asks Beds24 for it.
//
// The repository does hold such code, for filling a test account with
// invented data (package demodata, used by cmd/beds24-demo-data). This test
// asks the Go tool which packages the server program is built from, and
// fails if that one is among them.
func TestServerIsBuiltWithoutTheCodeThatCreatesBookings(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go command is not on the PATH")
	}
	list := exec.Command(goTool, "list", "-deps", "github.com/sliproad/beds24-mcp/cmd/beds24-mcp")
	list.Dir = "../.."
	output, err := list.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	packages := strings.Fields(string(output))
	if !slices.Contains(packages, "github.com/sliproad/beds24-mcp/internal/tools") {
		t.Fatalf("go list did not describe the server program: %d packages", len(packages))
	}
	for _, pkg := range packages {
		if strings.HasSuffix(pkg, "/internal/demodata") || strings.HasSuffix(pkg, "/internal/beds24test") {
			t.Errorf("the server program is built with %s", pkg)
		}
	}
}
