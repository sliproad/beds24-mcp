package demodata_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sliproad/beds24-mcp/internal/beds24test"
	"github.com/sliproad/beds24-mcp/internal/demodata"
)

// These tests run the program against the stand-in for Beds24. The three
// calls that create things follow Beds24's API description and have not been
// seen on the live API, so what is proven here is the program's own logic:
// what it sends, in which order, what it refuses, and that a second run
// changes nothing.

const owner int64 = 3003

// The day the data is laid out around: a Saturday.
var day = time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC)

// Every permission the program's invite code should have.
var everything = []string{
	"read:bookings", "write:bookings", "read:bookings-personal", "write:bookings-personal",
	"read:bookings-financial", "write:bookings-financial",
	"read:inventory", "write:inventory", "read:properties", "write:properties",
}

// newAccount returns a stand-in with one account as Beds24 hands it out at
// sign-up: one property with one room type, and nothing for sale.
func newAccount(t *testing.T) *beds24test.Fake {
	t.Helper()
	fake := beds24test.New(func() time.Time { return day.Add(8 * time.Hour) })
	fake.AllowSetup = true
	fake.AddNewAccount(owner, beds24test.Property{
		ID: 500, Name: "My property", Type: "hotel", Currency: "USD",
		Rooms: []beds24test.Room{{ID: 501, Name: "Room 1", Units: 1, MaxGuests: 2}},
	})
	return fake
}

// options returns what Run needs for the stand-in. With a nil out the
// program's sentences are thrown away.
func options(fake *beds24test.Fake, out *bytes.Buffer) demodata.Options {
	o := demodata.Options{
		Plan:      demodata.NewPlan(day),
		BaseURL:   "https://api.beds24.test/v2",
		HTTP:      fake.HTTPClient(),
		UserAgent: "test",
	}
	if out != nil {
		o.Out = out
	}
	return o
}

func TestANewAccountIsFilled(t *testing.T) {
	fake := newAccount(t)
	var out bytes.Buffer
	o := options(fake, &out)
	o.InviteCode = fake.InviteCode(owner, everything...)
	var kept string
	o.TokenReceived = func(refreshToken string) { kept = refreshToken }

	report, err := demodata.Run(context.Background(), o)
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if len(report.Problems) > 0 {
		t.Fatalf("problems: %v\n%s", report.Problems, out.String())
	}

	// The property the account came with has become the demo's property.
	properties := fake.Properties(owner)
	if len(properties) != 1 {
		t.Fatalf("the account has %d properties, want 1", len(properties))
	}
	property := properties[0]
	if property.ID != 500 || property.Name != "Harbor House" {
		t.Errorf("property = %d %q, want the account's own property renamed to Harbor House", property.ID, property.Name)
	}
	var rooms []string
	for _, room := range property.Rooms {
		rooms = append(rooms, fmt.Sprintf("%s x%d", room.Name, room.Units))
	}
	if got, want := strings.Join(rooms, "; "), "Sea view apartment x1; Garden studio x1; Double room x2"; got != want {
		t.Errorf("room types = %s, want %s", got, want)
	}
	// The room type the account came with was renamed, not left beside the
	// new ones.
	if property.Rooms[0].ID != 501 {
		t.Errorf("the first room type has id %d; the account's own (501) should have been reused", property.Rooms[0].ID)
	}

	// Ten bookings, on the dates the plan works out.
	bookings := fake.Bookings(owner)
	if len(bookings) != 10 || report.Created != 10 || report.Kept != 0 {
		t.Fatalf("bookings in Beds24 = %d, created = %d, kept = %d; want 10, 10, 0", len(bookings), report.Created, report.Kept)
	}
	find := func(lastName string) beds24test.Booking {
		for _, b := range bookings {
			if b.LastName == lastName {
				return b
			}
		}
		t.Fatalf("no booking for %s", lastName)
		return beds24test.Booking{}
	}
	emma := find("Smith")
	if emma.Arrival != "2027-01-10" || emma.Departure != "2027-01-14" || emma.ArrivalTime != "10:00 PM" || emma.Price != 480 || emma.Adults != 2 {
		t.Errorf("Emma's booking = %+v", emma)
	}
	if !strings.Contains(emma.Comments, "late check-in") {
		t.Errorf("Emma's comment was not passed on: %q", emma.Comments)
	}
	if hannah := find("Reed"); hannah.Status != "request" || hannah.Children != 1 {
		t.Errorf("Hannah's booking = %+v, want one on request with a child", hannah)
	}
	if grace := find("Miller"); grace.Arrival != "2027-01-06" || grace.Departure != "2027-01-10" {
		t.Errorf("Grace, who is already in the house, has %s to %s", grace.Arrival, grace.Departure)
	}

	// What it says, and what it cost.
	for _, want := range []string{
		"Connected to Beds24 account 3003.",
		`renamed the property "My property" to "Harbor House"`,
		`renamed the room type "Room 1" to "Sea view apartment"`,
		`added the room type "Double room"`,
		"Calendar: open for sale for 60 nights, 2027-01-09 to 2027-03-09.",
		"Bookings: 10 created.",
		"Checked: all 10 bookings are in Beds24",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not say %q:\n%s", want, out.String())
		}
	}
	if report.Requests > 12 {
		t.Errorf("the run made %d requests; it should stay near eleven:\n%s", report.Requests, strings.Join(fake.Calls(), "\n"))
	}
	if report.Credits != float64(report.Requests) {
		t.Errorf("credits = %v for %d requests of cost 1", report.Credits, report.Requests)
	}
	if kept == "" || report.RefreshToken != kept {
		t.Errorf("the access was not handed over for a second run: %q, %q", kept, report.RefreshToken)
	}

	// The calendar is opened before the first booking is made.
	calls := fake.Calls()
	calendar, firstBooking := slices.Index(calls, "POST /inventory/rooms/calendar"), slices.Index(calls, "POST /bookings")
	if calendar < 0 || firstBooking < 0 || calendar > firstBooking {
		t.Errorf("the calendar must be opened before bookings are made; calls were:\n%s", strings.Join(calls, "\n"))
	}

	t.Run("a second run adds nothing", func(t *testing.T) {
		var again bytes.Buffer
		o := options(fake, &again)
		o.RefreshToken = kept
		report, err := demodata.Run(context.Background(), o)
		if err != nil || len(report.Problems) > 0 {
			t.Fatalf("second run: %v, problems %v\n%s", err, report.Problems, again.String())
		}
		if report.Created != 0 || report.Kept != 10 || len(fake.Bookings(owner)) != 10 {
			t.Errorf("created = %d, kept = %d, bookings in Beds24 = %d; want 0, 10, 10", report.Created, report.Kept, len(fake.Bookings(owner)))
		}
		if len(fake.Properties(owner)) != 1 || len(fake.Properties(owner)[0].Rooms) != 3 {
			t.Errorf("the second run changed the property: %+v", fake.Properties(owner))
		}
		for _, want := range []string{`Property: "Harbor House" is there with its 3 room types.`, "Bookings: 10 already there."} {
			if !strings.Contains(again.String(), want) {
				t.Errorf("the output does not say %q:\n%s", want, again.String())
			}
		}
	})

	t.Run("a later run puts back what was changed while trying things out", func(t *testing.T) {
		// Somebody extended Emma's stay through the connector and added a
		// note to Hannah's booking.
		fake.Edit(owner, emma.ID, func(b *beds24test.Booking) { b.Departure = "2027-01-15"; b.Notes = "Extended by one night." })
		fake.Edit(owner, find("Reed").ID, func(b *beds24test.Booking) { b.Notes = "Cot placed in the room." })

		var again bytes.Buffer
		o := options(fake, &again)
		o.RefreshToken = kept
		report, err := demodata.Run(context.Background(), o)
		if err != nil || len(report.Problems) > 0 {
			t.Fatalf("third run: %v, problems %v\n%s", err, report.Problems, again.String())
		}
		if report.Restored != 2 || report.Kept != 8 || report.Created != 0 {
			t.Errorf("restored = %d, kept = %d, created = %d; want 2, 8, 0", report.Restored, report.Kept, report.Created)
		}
		back, _ := fake.Booking(owner, emma.ID)
		if back.Departure != "2027-01-14" || back.Notes != "" {
			t.Errorf("Emma's booking after the run: departure %s, notes %q", back.Departure, back.Notes)
		}
		if len(fake.Bookings(owner)) != 10 {
			t.Errorf("the account has %d bookings; a changed booking must be put back, not made again", len(fake.Bookings(owner)))
		}
		if want := "Bookings: 2 put back as planned (Emma Smith, Hannah Reed), 8 already there."; !strings.Contains(again.String(), want) {
			t.Errorf("the output does not say %q:\n%s", want, again.String())
		}
	})

	t.Run("its access can be removed", func(t *testing.T) {
		if err := demodata.Cancel(context.Background(), options(fake, nil), kept); err != nil {
			t.Fatal(err)
		}
		if fake.RefreshTokens() != 0 {
			t.Errorf("%d refresh token(s) are still alive", fake.RefreshTokens())
		}
	})
}

func TestAnAccountWithoutAPropertyGetsOne(t *testing.T) {
	fake := beds24test.New(func() time.Time { return day.Add(8 * time.Hour) })
	fake.AllowSetup = true
	fake.AddNewAccount(owner)
	var out bytes.Buffer
	o := options(fake, &out)
	o.InviteCode = fake.InviteCode(owner, everything...)

	report, err := demodata.Run(context.Background(), o)
	if err != nil || len(report.Problems) > 0 {
		t.Fatalf("Run: %v, problems %v\n%s", err, report.Problems, out.String())
	}
	properties := fake.Properties(owner)
	if len(properties) != 1 || properties[0].Name != "Harbor House" || len(properties[0].Rooms) != 3 {
		t.Fatalf("properties = %+v", properties)
	}
	if properties[0].City != "Portland" || properties[0].Currency != "USD" {
		t.Errorf("the new property lost its details: %+v", properties[0])
	}
	if len(fake.Bookings(owner)) != 10 {
		t.Errorf("bookings = %d, want 10", len(fake.Bookings(owner)))
	}
}

// TestWhatSomebodyElseMadeIsNotRenamed: one booking that the program did not
// make is enough for it to keep its hands off the property that is there.
func TestWhatSomebodyElseMadeIsNotRenamed(t *testing.T) {
	fake := newAccount(t)
	theirs := fake.AddBooking(owner, beds24test.Booking{RoomID: 501, Arrival: "2027-01-20", Departure: "2027-01-22", FirstName: "Somebody", LastName: "Else"})
	var out bytes.Buffer
	o := options(fake, &out)
	o.InviteCode = fake.InviteCode(owner, everything...)

	report, err := demodata.Run(context.Background(), o)
	if err != nil || len(report.Problems) > 0 {
		t.Fatalf("Run: %v, problems %v\n%s", err, report.Problems, out.String())
	}
	properties := fake.Properties(owner)
	if len(properties) != 2 {
		t.Fatalf("the account has %d properties, want its own and the demo's", len(properties))
	}
	if properties[0].Name != "My property" || len(properties[0].Rooms) != 1 || properties[0].Rooms[0].Name != "Room 1" {
		t.Errorf("the account's own property was changed: %+v", properties[0])
	}
	if properties[1].Name != "Harbor House" || len(properties[1].Rooms) != 3 {
		t.Errorf("the demo's property = %+v", properties[1])
	}
	if booking, _ := fake.Booking(owner, theirs); booking.RoomID != 501 || booking.LastName != "Else" || booking.Arrival != "2027-01-20" {
		t.Errorf("their booking was changed: %+v", booking)
	}
	// All ten of the plan's bookings are in the demo's rooms.
	inDemoRooms := 0
	for _, booking := range fake.Bookings(owner) {
		for _, room := range properties[1].Rooms {
			if booking.RoomID == room.ID {
				inDemoRooms++
			}
		}
	}
	if inDemoRooms != 10 || report.Created != 10 {
		t.Errorf("bookings in the demo's rooms = %d, created = %d; want 10 and 10", inDemoRooms, report.Created)
	}
	if !strings.Contains(out.String(), "They are left as they are, and so is the property they belong to.") {
		t.Errorf("the output does not say that their booking is left alone:\n%s", out.String())
	}
}

// TestAnAccountInUseIsLeftAlone checks the refusals. In each case nothing
// at all may be written.
func TestAnAccountInUseIsLeftAlone(t *testing.T) {
	refused := func(t *testing.T, fake *beds24test.Fake, o demodata.Options, wantWords string) {
		t.Helper()
		_, err := demodata.Run(context.Background(), o)
		var userErr *demodata.UserError
		if !errors.As(err, &userErr) {
			t.Fatalf("Run = %v, want a refusal meant for the person", err)
		}
		if !strings.Contains(err.Error(), wantWords) {
			t.Errorf("the refusal does not say %q: %s", wantWords, err)
		}
		if fake.Writes() != 0 {
			t.Errorf("the account was changed (%d writes) although the program refused", fake.Writes())
		}
	}

	t.Run("several properties", func(t *testing.T) {
		fake := newAccount(t)
		fake.AddNewAccount(owner,
			beds24test.Property{ID: 500, Name: "Hotel Hudson", Rooms: []beds24test.Room{{ID: 501, Name: "Double"}}},
			beds24test.Property{ID: 600, Name: "Hotel Lincoln", Rooms: []beds24test.Room{{ID: 601, Name: "Double"}}})
		o := options(fake, nil)
		o.InviteCode = fake.InviteCode(owner, everything...)
		refused(t, fake, o, "has 2 properties")
	})

	t.Run("bookings of its own", func(t *testing.T) {
		fake := newAccount(t)
		for i := range 6 {
			fake.AddBooking(owner, beds24test.Booking{RoomID: 501, Arrival: fmt.Sprintf("2027-02-%02d", i+1), Departure: fmt.Sprintf("2027-02-%02d", i+2), FirstName: "Real", LastName: "Guest"})
		}
		o := options(fake, nil)
		o.InviteCode = fake.InviteCode(owner, everything...)
		refused(t, fake, o, "already has 6 bookings that this program did not make")

		// With -force it goes ahead. Even then it renames nothing: the
		// demo's property is made beside the one that has those bookings.
		var out bytes.Buffer
		o = options(fake, &out)
		o.InviteCode = fake.InviteCode(owner, everything...)
		o.Force = true
		report, err := demodata.Run(context.Background(), o)
		if err != nil {
			t.Fatalf("with Force: %v\n%s", err, out.String())
		}
		if report.Created != 10 || len(fake.Bookings(owner)) != 16 {
			t.Errorf("created = %d, bookings = %d; want 10 and 16", report.Created, len(fake.Bookings(owner)))
		}
		if properties := fake.Properties(owner); len(properties) != 2 || properties[0].Name != "My property" {
			t.Errorf("properties after -force = %+v", properties)
		}
	})

	t.Run("an invite code that cannot write", func(t *testing.T) {
		fake := newAccount(t)
		o := options(fake, nil)
		o.InviteCode = fake.InviteCode(owner, "read:bookings", "write:bookings", "read:bookings-personal", "read:inventory", "read:properties")
		refused(t, fake, o, "inventory (write)")
	})

	t.Run("an invite code that cannot set up the property", func(t *testing.T) {
		fake := newAccount(t)
		o := options(fake, nil)
		o.InviteCode = fake.InviteCode(owner, "read:bookings", "write:bookings", "read:bookings-personal", "read:inventory", "write:inventory", "read:properties")
		refused(t, fake, o, "properties (write) is missing")
	})

	t.Run("an invite code Beds24 does not know", func(t *testing.T) {
		fake := newAccount(t)
		o := options(fake, nil)
		o.InviteCode = "not-a-code"
		refused(t, fake, o, "did not accept that invite code")
	})
}

func TestADryRunContactsNobody(t *testing.T) {
	fake := newAccount(t)
	var out bytes.Buffer
	o := options(fake, &out)
	o.DryRun = true
	if _, err := demodata.Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("a dry run made requests: %v", calls)
	}
	for _, want := range []string{"Harbor House", "2027-01-10 to 2027-01-14  Sea view apartment   Emma Smith", "nothing was sent to Beds24"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan does not show %q:\n%s", want, out.String())
		}
	}
}

// TestACalendarThatStaysClosedIsReported covers the failure that matters
// most for a demonstration: if the calendar cannot be opened, the bookings
// are still made, and the program says that stays cannot be extended.
func TestACalendarThatStaysClosedIsReported(t *testing.T) {
	fake := newAccount(t)
	fake.Intercept = func(r *http.Request) *http.Response {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/inventory/rooms/calendar") {
			return beds24test.Response(http.StatusForbidden, `{"success":false,"type":"error","code":403,"error":"Token does not have the required scope"}`, nil)
		}
		return nil
	}
	var out bytes.Buffer
	o := options(fake, &out)
	o.InviteCode = fake.InviteCode(owner, everything...)

	report, err := demodata.Run(context.Background(), o)
	if err != nil {
		t.Fatalf("Run stopped although the rest could still be done: %v", err)
	}
	if report.Created != 10 {
		t.Errorf("created = %d bookings, want 10 in spite of the calendar", report.Created)
	}
	problems := strings.Join(report.Problems, "\n")
	for _, want := range []string{
		"The calendar could not be opened for sale",
		"Token does not have the required scope",
		"Open it by hand",
		// Reading back shows the consequence, per room type.
		`"Sea view apartment": Beds24 does not show the nights as planned`,
	} {
		if !strings.Contains(problems, want) {
			t.Errorf("the problems do not say %q:\n%s", want, problems)
		}
	}
}

// TestThePlanTellsItsStory checks the invented data itself: it has to hold
// the situations the demonstration asks about, on whichever day it is made.
func TestThePlanTellsItsStory(t *testing.T) {
	for _, start := range []time.Time{day, time.Date(2027, 2, 27, 15, 30, 0, 0, time.UTC), time.Date(2027, 12, 30, 0, 0, 0, 0, time.UTC)} {
		plan := demodata.NewPlan(start)
		who := func(offset int, arriving bool) string {
			var names []string
			for _, stay := range plan.Stays {
				if (arriving && stay.From == offset) || (!arriving && stay.From+stay.Nights == offset) {
					names = append(names, stay.Guest())
				}
			}
			slices.Sort(names)
			return strings.Join(names, ", ")
		}
		if got := who(0, true); got != "Chloe Young, Ethan Walker" {
			t.Errorf("arriving today: %s", got)
		}
		if got := who(0, false); got != "Daniel Brooks" {
			t.Errorf("leaving today: %s", got)
		}
		if got := who(1, true); got != "Emma Smith, Hannah Reed" {
			t.Errorf("arriving tomorrow: %s", got)
		}
		if got := who(1, false); got != "Grace Miller, Olivia Brown" {
			t.Errorf("leaving tomorrow: %s", got)
		}

		// No room type ever holds more guests than it has rooms, and every
		// stay is in a room type the plan has.
		units := map[string]int{}
		for _, room := range plan.Rooms {
			units[room.Name] = room.Units
		}
		for offset := -5; offset < 20; offset++ {
			booked := map[string]int{}
			for _, stay := range plan.Stays {
				if units[stay.Room] == 0 {
					t.Fatalf("%s is booked into %q, which the plan does not have", stay.Guest(), stay.Room)
				}
				if stay.From <= offset && offset < stay.From+stay.Nights {
					booked[stay.Room]++
				}
			}
			for room, count := range booked {
				if count > units[room] {
					t.Errorf("%s is overbooked %d days from the plan's day: %d guests, %d rooms", room, offset, count, units[room])
				}
			}
		}

		// Dates follow the calendar across the end of a month and a year.
		emma := plan.Stays[1]
		if emma.LastName != "Smith" {
			t.Fatalf("the second stay is %s, not Emma Smith", emma.Guest())
		}
		arrival, _ := time.Parse("2006-01-02", emma.Arrival(plan.Day))
		departure, _ := time.Parse("2006-01-02", emma.Departure(plan.Day))
		if got := departure.Sub(arrival); got != 4*24*time.Hour {
			t.Errorf("Emma's stay from %s is %v long, want four nights", start.Format("2006-01-02"), got)
		}
	}

	var story bytes.Buffer
	demodata.Story(&story, demodata.NewPlan(day))
	for _, want := range []string{
		"Today, Sat 9 Jan: arriving Ethan Walker, Chloe Young; leaving Daniel Brooks.",
		"Tomorrow, Sun 10 Jan: arriving Emma Smith, Hannah Reed; leaving Grace Miller, Olivia Brown.",
		"Emma Smith has the Sea view apartment from Sun 10 Jan and leaves on Thu 14 Jan. The night of Thu 14 Jan is free; the one after it is booked.",
	} {
		if !strings.Contains(story.String(), want) {
			t.Errorf("the story does not say %q:\n%s", want, story.String())
		}
	}
}
