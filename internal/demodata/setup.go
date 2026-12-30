package demodata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sliproad/beds24-mcp/internal/beds24"
)

// How the plan gets into Beds24, and what the program is careful about:
//
//   - It looks before it writes. Everything that is already there (the
//     property, a room type, a booking) is kept and not made a second time,
//     so the program can be run again after a failure.
//   - Run again later, it puts its own bookings back as planned: dates that
//     were changed and notes that were added while trying the connector out.
//     That is what makes a demonstration repeatable.
//   - It refuses an account that does not look like an empty test account:
//     more than one property, or more than a handful of bookings it did not
//     make. Invented guests have no place in an account that is in use.
//   - It makes few requests: about eleven for a whole run. Beds24 allows an
//     account 100 credits per five minutes, and a request costs about one.
//   - It checks its own work at the end, by reading back what a guest of the
//     connector would see.
//
// The three calls that write (POST /properties, /inventory/rooms/calendar
// and /bookings) follow Beds24's API description. None of them had been run
// against the live API when this was written, so every answer is read
// tolerantly and every refusal is passed on in Beds24's own words.

// maxForeignBookings is how many bookings the program did not make it
// accepts in an account before it refuses to add to them. A trial account
// may hold a sample or two; an account in use holds hundreds.
const maxForeignBookings = 5

// Options is what Run needs.
type Options struct {
	Plan Plan

	// BaseURL is the address of the Beds24 API, HTTP the client to reach it
	// with, and UserAgent how the program names itself to Beds24.
	BaseURL   string
	HTTP      *http.Client
	UserAgent string

	// InviteCode is a new invite code from the test account. When
	// RefreshToken is set it is used instead: it is what an earlier run that
	// did not finish left behind.
	InviteCode   string
	RefreshToken string
	// TokenReceived, when set, is called with the refresh token as soon as
	// Beds24 has issued one, so that the caller can keep it for a second run.
	// An invite code may work only once.
	TokenReceived func(refreshToken string)

	// DryRun prints the plan and contacts nobody.
	DryRun bool
	// Force goes ahead in an account that does not look empty.
	Force bool
	// Out is where progress is written, one sentence per line.
	Out io.Writer
}

// Report is what a run did.
type Report struct {
	AccountID  int64
	PropertyID int64
	// Created, Kept and Restored count the bookings of the plan that this
	// run made, that were already there as planned, and that were there but
	// had been changed and were put back.
	Created  int
	Kept     int
	Restored int
	// Problems are the things that did not work but did not stop the run. An
	// empty list means the account is ready.
	Problems []string
	// Requests and Credits are what the run cost the account.
	Requests int
	Credits  float64
	// RefreshToken is the credential the run used. The caller cancels it
	// when the work is done (see Cancel) or keeps it for another run.
	RefreshToken string
}

// A UserError is a failure that the person running the program can fix:
// a wrong invite code, a missing permission, an account that is not empty.
// Its text is meant to be shown as it is.
type UserError struct{ Message string }

func (e *UserError) Error() string { return e.Message }

func userError(format string, args ...any) error {
	return &UserError{Message: fmt.Sprintf(format, args...)}
}

// run holds what one run needs between its steps.
type run struct {
	Options
	api    *beds24.Client
	http   *http.Client
	meter  *meter
	token  string
	scopes []string
	// before is what the account's bookings were when the run started. The
	// run reads them once, to decide whether the account is a test account,
	// and uses the same list to see which of its own bookings exist already.
	before []beds24.Booking
	// untouched is true when none of those bookings is somebody else's.
	// Only then does the run rename what it finds in the account.
	untouched bool
	report    Report
}

// Run carries out the plan and reports what it did. The returned error is
// for what stopped the run; what merely went wrong along the way is in
// Report.Problems.
func Run(ctx context.Context, o Options) (Report, error) {
	if o.Out == nil {
		o.Out = io.Discard
	}
	r := &run{Options: o}
	r.say("Beds24 demo data for %s", o.Plan.Day.Format("Monday 2 January 2006"))

	if o.DryRun {
		r.describePlan()
		r.say("")
		r.say("This was a dry run: nothing was sent to Beds24.")
		return r.report, nil
	}

	base := o.HTTP
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	r.meter = &meter{next: base.Transport}
	r.http = &http.Client{Transport: r.meter, Timeout: base.Timeout}
	r.api = beds24.New(o.BaseURL, r.http, o.UserAgent)
	// done adds what the run cost to the report, whichever way it ends.
	done := func(err error) (Report, error) {
		r.report.Requests, r.report.Credits = r.meter.requests, r.meter.credits
		return r.report, err
	}

	if err := r.connect(ctx); err != nil {
		return done(err)
	}
	property, err := r.prepareProperty(ctx)
	if err != nil {
		return done(err)
	}
	r.report.PropertyID = property.ID
	// The calendar comes before the bookings. Whether Beds24 counts bookings
	// into the number of rooms on offer is not documented; opened first, the
	// rooms are on offer and each booking then takes one, whichever it is.
	r.openCalendar(ctx, property)
	r.makeBookings(ctx, property)
	r.check(ctx, property)
	return done(nil)
}

// Cancel removes the program's own access to the account at Beds24. Call it
// when a run has finished without problems.
func Cancel(ctx context.Context, o Options, refreshToken string) error {
	client := o.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return beds24.New(o.BaseURL, client, o.UserAgent).DeleteRefreshToken(ctx, refreshToken)
}

func (r *run) say(format string, args ...any) {
	fmt.Fprintf(r.Out, format+"\n", args...)
}

// problem records something that went wrong without stopping the run.
func (r *run) problem(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	r.report.Problems = append(r.report.Problems, text)
	r.say("PROBLEM: %s", text)
}

// ---------------------------------------------------------------------------
// Step 1: credentials
// ---------------------------------------------------------------------------

// The permissions an invite code for this program needs, in the words of
// the Beds24 page where the code is created.
const neededPermissions = "bookings, bookings-personal, bookings-financial, inventory and properties, each with read and write"

func (r *run) connect(ctx context.Context) error {
	switch {
	case r.RefreshToken != "":
		fresh, err := r.api.RefreshAccessToken(ctx, r.RefreshToken)
		if err != nil {
			if beds24.IsUnauthorized(err) {
				return userError("Beds24 no longer accepts the access saved by an earlier run. Start again with a new invite code.")
			}
			return explainBeds24("renewing the saved access", err)
		}
		r.token = fresh.Token
		r.report.RefreshToken = r.RefreshToken

	case strings.TrimSpace(r.InviteCode) != "":
		tokens, err := r.api.ExchangeInviteCode(ctx, strings.TrimSpace(r.InviteCode), "Slip Road demo data")
		if err != nil {
			if beds24.IsUnauthorized(err) {
				return userError("Beds24 did not accept that invite code. A code expires 24 hours after it is created and may stop working once it has been used. Create a new one and try again.")
			}
			return explainBeds24("exchanging the invite code", err)
		}
		r.token = tokens.Token
		r.report.RefreshToken = tokens.RefreshToken
		if r.TokenReceived != nil {
			r.TokenReceived(tokens.RefreshToken)
		}

	default:
		return userError("No invite code was given.")
	}

	details, err := r.api.TokenDetails(ctx, r.token)
	if err != nil {
		return explainBeds24("reading what the invite code allows", err)
	}
	if !details.Valid {
		return userError("Beds24 reports the new access as not valid. Create a new invite code and try again.")
	}
	r.scopes = details.Scopes
	r.report.AccountID = details.OwnerID
	r.say("Connected to Beds24 account %d.", details.OwnerID)

	// Without these two nothing useful can be done. The others are checked
	// when they are needed, or show in what Beds24 answers.
	var missing []string
	for _, area := range []string{"bookings", "inventory"} {
		if !r.may("write", area) {
			missing = append(missing, area+" (write)")
		}
	}
	for _, area := range []string{"bookings", "bookings-personal", "inventory", "properties"} {
		if !r.may("read", area) {
			missing = append(missing, area+" (read)")
		}
	}
	if len(missing) > 0 {
		return userError("The invite code is missing permissions this program needs: %s. Create a new invite code with all of these ticked: %s.",
			strings.Join(missing, ", "), neededPermissions)
	}
	return nil
}

// may reports whether the token has a permission. Beds24 names them
// "<access>:<area>", for example "write:bookings".
func (r *run) may(access, area string) bool {
	return slices.Contains(r.scopes, access+":"+area) || slices.Contains(r.scopes, "all:"+area)
}

// ---------------------------------------------------------------------------
// Step 2: the property and its room types
// ---------------------------------------------------------------------------

func sameName(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// prepareProperty makes sure the account has the plan's property with the
// plan's room types, and returns it as Beds24 has it.
func (r *run) prepareProperty(ctx context.Context) (beds24.Property, error) {
	plan := r.Plan
	var done []string // what was changed, for the final sentence

	// Reading, working out what is missing, and writing it may take two
	// rounds (the property first, then its rooms). A third means that Beds24
	// accepted a request without acting on it.
	for round := 1; ; round++ {
		properties, _, err := r.api.Properties(ctx, r.token)
		if err != nil {
			return beds24.Property{}, explainBeds24("reading the account's properties", err)
		}

		if round == 1 {
			if err := r.refuseAccountInUse(ctx, properties); err != nil {
				return beds24.Property{}, err
			}
		}

		// Which property is ours?
		var target *beds24.Property
		rename := false
		for i := range properties {
			if sameName(properties[i].Name, plan.Property.Name) {
				target = &properties[i]
			}
		}
		switch {
		case target != nil:
		case len(properties) == 1 && r.untouched:
			// A new account comes with one property, named at sign-up. In an
			// account without a single booking it becomes the demo's
			// property. Where somebody's bookings exist, nothing of theirs is
			// renamed: the demo's property is created beside it.
			target, rename = &properties[0], true
		case len(properties) > 1 && !r.Force:
			return beds24.Property{}, userError("This Beds24 account has %d properties and none of them is called %q. The program is meant for an empty test account. To add %q to this account all the same, run it again with -force.",
				len(properties), plan.Property.Name, plan.Property.Name)
		}

		// Work out the one request that brings the account closer.
		var item map[string]any
		if target == nil {
			item = map[string]any{
				"name": plan.Property.Name, "propertyType": plan.Property.Type, "currency": plan.Property.Currency,
				"city": plan.Property.City, "country": plan.Property.Country,
			}
			done = append(done, fmt.Sprintf("created the property %q", plan.Property.Name))
		} else {
			item = map[string]any{"id": target.ID}
			if rename {
				item["name"] = plan.Property.Name
				done = append(done, fmt.Sprintf("renamed the property %q to %q", target.Name, plan.Property.Name))
			}
			if rooms := roomChanges(plan, *target, r.untouched, &done); len(rooms) > 0 {
				item["roomTypes"] = rooms
			}
			if len(item) == 1 {
				// Nothing left to do.
				if len(done) == 0 {
					r.say("Property: %q is there with its %d room types.", target.Name, len(plan.Rooms))
				} else {
					r.say("Property: %s.", strings.Join(done, "; "))
				}
				return *target, nil
			}
		}

		if round > 2 {
			return beds24.Property{}, userError("Beds24 accepted the changes to the property but they do not show. Set it up by hand: a property called %q with the room types %s. Then run the program again.",
				plan.Property.Name, describeRooms(plan))
		}
		if !r.may("write", "properties") {
			return beds24.Property{}, userError("The property has to be set up, and the invite code does not allow that: properties (write) is missing. Create a new invite code with all of these ticked: %s.", neededPermissions)
		}
		results, err := r.post(ctx, "/properties", []map[string]any{item})
		if err != nil {
			return beds24.Property{}, explainBeds24("setting up the property", err)
		}
		if refusal := results.refusal(0); refusal != "" {
			return beds24.Property{}, userError("Beds24 did not accept the property: %s. Set it up by hand: a property called %q with the room types %s. Then run the program again.",
				refusal, plan.Property.Name, describeRooms(plan))
		}
	}
}

// roomChanges returns what has to be sent so that the property has the
// plan's room types. A room type with the right name is kept. For one that
// is missing, a new one is added; except that in an account without any
// booking (reuse), a room type the plan has no use for is renamed instead,
// because a new account comes with one.
func roomChanges(plan Plan, property beds24.Property, reuse bool, done *[]string) []map[string]any {
	wanted := map[string]bool{}
	for _, room := range plan.Rooms {
		wanted[strings.ToLower(room.Name)] = true
	}
	var spare []beds24.Room // existing room types that are not in the plan
	existing := map[string]beds24.Room{}
	for _, room := range property.Rooms {
		key := strings.ToLower(strings.TrimSpace(room.Name))
		if wanted[key] {
			existing[key] = room
		} else if reuse {
			spare = append(spare, room)
		}
	}

	var changes []map[string]any
	for _, room := range plan.Rooms {
		fields := map[string]any{"name": room.Name, "roomType": room.Type, "qty": room.Units, "maxPeople": room.MaxPeople}
		if have, ok := existing[strings.ToLower(room.Name)]; ok {
			if have.Units == room.Units {
				continue
			}
			changes = append(changes, map[string]any{"id": have.ID, "qty": room.Units})
			*done = append(*done, fmt.Sprintf("set %q to %d rooms", room.Name, room.Units))
			continue
		}
		if len(spare) > 0 {
			fields["id"] = spare[0].ID
			*done = append(*done, fmt.Sprintf("renamed the room type %q to %q", spare[0].Name, room.Name))
			spare = spare[1:]
		} else {
			*done = append(*done, fmt.Sprintf("added the room type %q", room.Name))
		}
		changes = append(changes, fields)
	}
	return changes
}

func describeRooms(plan Plan) string {
	var parts []string
	for _, room := range plan.Rooms {
		parts = append(parts, fmt.Sprintf("%q (%d)", room.Name, room.Units))
	}
	return strings.Join(parts, ", ")
}

// refuseAccountInUse stops the run when the account holds more bookings
// than a test account would, counting only those the plan does not explain.
func (r *run) refuseAccountInUse(ctx context.Context, properties []beds24.Property) error {
	bookings, err := r.existingBookings(ctx)
	if err != nil {
		return err
	}
	r.before = bookings
	foreign := 0
	for _, booking := range bookings {
		if _, planned := r.match(booking, properties); !planned {
			foreign++
		}
	}
	r.untouched = foreign == 0
	switch {
	case foreign == 0:
	case foreign > maxForeignBookings && !r.Force:
		return userError("This Beds24 account already has %d bookings that this program did not make. It is meant for an empty test account, and invented guests do not belong in one that is in use. If this really is a test account, run the program again with -force.", foreign)
	default:
		r.say("The account has %d booking(s) that this program did not make. They are left as they are, and so is the property they belong to.", foreign)
	}
	return nil
}

// existingBookings reads the bookings around the plan's day: everything
// that has not ended more than a month ago.
func (r *run) existingBookings(ctx context.Context) ([]beds24.Booking, error) {
	bookings, _, _, err := r.api.Bookings(ctx, r.token, beds24.BookingQuery{
		DepartureFrom: r.Plan.Day.AddDate(0, 0, -30).Format(dateLayout),
		Statuses:      []string{beds24.StatusConfirmed, beds24.StatusNew, beds24.StatusRequest, beds24.StatusBlack, beds24.StatusInquiry},
	}, 500)
	if err != nil {
		return nil, explainBeds24("reading the account's bookings", err)
	}
	return bookings, nil
}

// match finds the stay of the plan that a booking in Beds24 is: the same
// guest in the same room type. The dates are not looked at, because moving
// them is exactly what somebody trying the connector out does.
func (r *run) match(booking beds24.Booking, properties []beds24.Property) (Stay, bool) {
	roomName := ""
	for _, property := range properties {
		for _, room := range property.Rooms {
			if room.ID == booking.RoomID {
				roomName = room.Name
			}
		}
	}
	for _, stay := range r.Plan.Stays {
		if sameName(booking.FirstName, stay.FirstName) && sameName(booking.LastName, stay.LastName) &&
			(roomName == "" || sameName(roomName, stay.Room)) {
			return stay, true
		}
	}
	return Stay{}, false
}

// ---------------------------------------------------------------------------
// Step 3: the calendar
// ---------------------------------------------------------------------------

// openCalendar offers every room of the plan for sale, with a price, from
// the plan's day on. A new Beds24 account offers nothing: until this is
// done the connector reports every night as closed, and refuses to extend a
// stay into one.
func (r *run) openCalendar(ctx context.Context, property beds24.Property) {
	from := r.Plan.Day.Format(dateLayout)
	to := r.Plan.Day.AddDate(0, 0, r.Plan.OpenNights-1).Format(dateLayout)
	byHand := fmt.Sprintf("Open it by hand: in the Beds24 calendar, for each room type, set the dates %s to %s to the number of rooms and a price.", from, to)

	var items []map[string]any
	var names []string // the room type each item is for
	for _, room := range r.Plan.Rooms {
		id := roomID(property, room.Name)
		if id == 0 {
			continue
		}
		names = append(names, room.Name)
		items = append(items, map[string]any{
			"roomId": id,
			"calendar": []map[string]any{{
				"from": from, "to": to,
				"numAvail": room.Units, "minStay": 1, "price1": room.Price,
			}},
		})
	}
	results, err := r.post(ctx, "/inventory/rooms/calendar", items)
	if err != nil {
		r.problem("The calendar could not be opened for sale: %s. %s", explainBeds24("", err), byHand)
		return
	}
	refused := 0
	for i := range items {
		if refusal := results.refusal(i); refusal != "" {
			refused++
			r.problem("The calendar of %q could not be opened for sale: %s. %s", names[i], refusal, byHand)
		}
	}
	if refused == 0 {
		r.say("Calendar: open for sale for %d nights, %s to %s.", r.Plan.OpenNights, from, to)
	}
}

func roomID(property beds24.Property, name string) int64 {
	for _, room := range property.Rooms {
		if sameName(room.Name, name) {
			return room.ID
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// Step 4: the bookings
// ---------------------------------------------------------------------------

func (r *run) makeBookings(ctx context.Context, property beds24.Property) {
	plan := r.Plan
	have := map[string]beds24.Booking{}
	for _, booking := range r.before {
		if stay, planned := r.match(booking, []beds24.Property{property}); planned {
			have[stay.Guest()] = booking
		}
	}

	// Three kinds of work. Guests who are already in the house go in a
	// request of their own: an arrival date in the past is the one thing
	// here that Beds24 might turn down, and it should not take the other
	// bookings with it.
	var past, coming, changed []Stay
	for _, stay := range plan.Stays {
		booking, exists := have[stay.Guest()]
		switch {
		case !exists && stay.From < 0:
			past = append(past, stay)
		case !exists:
			coming = append(coming, stay)
		case booking.Arrival != stay.Arrival(plan.Day) || booking.Departure != stay.Departure(plan.Day) || strings.TrimSpace(booking.Notes) != "":
			changed = append(changed, stay)
		default:
			r.report.Kept++
		}
	}

	describe := func(stay Stay) string {
		return fmt.Sprintf("%s (%s, %s to %s)", stay.Guest(), stay.Room, stay.Arrival(plan.Day), stay.Departure(plan.Day))
	}
	send := func(batch []Stay, item func(Stay) map[string]any, verb string, count *int) {
		if len(batch) == 0 {
			return
		}
		var items []map[string]any
		for _, stay := range batch {
			items = append(items, item(stay))
		}
		results, err := r.post(ctx, "/bookings", items)
		for i, stay := range batch {
			switch {
			case err != nil:
				r.problem("The booking for %s was not %s: %s.", describe(stay), verb, explainBeds24("", err))
			case results.refusal(i) != "":
				r.problem("The booking for %s was not %s: %s.", describe(stay), verb, results.refusal(i))
			default:
				*count++
			}
		}
	}
	create := func(stay Stay) map[string]any {
		status := stay.Status
		if status == "" {
			status = beds24.StatusConfirmed
		}
		item := map[string]any{
			"roomId": roomID(property, stay.Room), "status": status,
			"arrival": stay.Arrival(plan.Day), "departure": stay.Departure(plan.Day),
			"numAdult": stay.Adults, "numChild": stay.Children,
			"firstName": stay.FirstName, "lastName": stay.LastName,
			"price": stay.Price,
		}
		if stay.ArrivalTime != "" {
			item["arrivalTime"] = stay.ArrivalTime
		}
		if stay.Comments != "" {
			item["comments"] = stay.Comments
		}
		return item
	}
	// Putting a booking back is the same kind of request the connector
	// makes: the booking's id, and the fields to change.
	restore := func(stay Stay) map[string]any {
		return map[string]any{
			"id":      have[stay.Guest()].ID,
			"arrival": stay.Arrival(plan.Day), "departure": stay.Departure(plan.Day),
			"notes": "",
		}
	}
	send(past, create, "created", &r.report.Created)
	send(coming, create, "created", &r.report.Created)
	send(changed, restore, "put back as planned", &r.report.Restored)

	var parts []string
	if r.report.Created > 0 {
		parts = append(parts, fmt.Sprintf("%d created", r.report.Created))
	}
	if r.report.Restored > 0 {
		var names []string
		for _, stay := range changed {
			names = append(names, stay.Guest())
		}
		parts = append(parts, fmt.Sprintf("%d put back as planned (%s)", r.report.Restored, strings.Join(names, ", ")))
	}
	if r.report.Kept > 0 {
		parts = append(parts, fmt.Sprintf("%d already there", r.report.Kept))
	}
	if len(parts) == 0 {
		parts = append(parts, "none could be made")
	}
	r.say("Bookings: %s.", strings.Join(parts, ", "))
}

// ---------------------------------------------------------------------------
// Step 5: reading it back
// ---------------------------------------------------------------------------

// check reads back what the connector's tools will read, and compares it
// with the plan: the bookings, and which nights can be sold.
func (r *run) check(ctx context.Context, property beds24.Property) {
	plan := r.Plan
	existing, err := r.existingBookings(ctx)
	if err != nil {
		r.problem("The bookings could not be read back: %v.", err)
		return
	}
	found := map[string]beds24.Booking{}
	for _, booking := range existing {
		if stay, planned := r.match(booking, []beds24.Property{property}); planned {
			found[stay.Guest()] = booking
		}
	}
	for _, stay := range plan.Stays {
		booking, ok := found[stay.Guest()]
		switch {
		case !ok:
			r.problem("Beds24 does not list a booking for %s (%s, %s to %s).", stay.Guest(), stay.Room, stay.Arrival(plan.Day), stay.Departure(plan.Day))
		case booking.Arrival != stay.Arrival(plan.Day) || booking.Departure != stay.Departure(plan.Day):
			r.problem("Beds24 lists the booking for %s from %s to %s; the plan has %s to %s.", stay.Guest(), booking.Arrival, booking.Departure, stay.Arrival(plan.Day), stay.Departure(plan.Day))
		}
	}

	// Two weeks of availability, compared night by night with what the plan
	// expects: a night is for sale when the plan leaves a room unbooked.
	const nights = 14
	rooms, _, err := r.api.Availability(ctx, r.token, beds24.AvailabilityQuery{
		PropertyIDs: []int64{property.ID},
		FirstNight:  plan.Day.Format(dateLayout),
		LastNight:   plan.Day.AddDate(0, 0, nights-1).Format(dateLayout),
	})
	if err != nil {
		r.problem("The availability could not be read back: %s.", explainBeds24("", err))
		return
	}
	wrong := 0
	for _, room := range plan.Rooms {
		id := roomID(property, room.Name)
		var got *beds24.RoomAvailability
		for i := range rooms {
			if rooms[i].RoomID == id {
				got = &rooms[i]
			}
		}
		if got == nil {
			r.problem("Beds24 returned no availability for %q.", room.Name)
			wrong++
			continue
		}
		var differ []string
		for offset := range nights {
			night := plan.Day.AddDate(0, 0, offset).Format(dateLayout)
			if free, known := got.Free[night]; !known || free != plan.free(room.Name, offset) {
				differ = append(differ, night)
			}
		}
		if len(differ) > 0 {
			wrong++
			r.problem("%q: Beds24 does not show the nights as planned on %s. A night that should be free and is not usually means that the calendar is not open for sale on it; the connector will then call it closed and refuse to move a stay onto it.",
				room.Name, strings.Join(differ, ", "))
		}
	}
	if len(r.report.Problems) == 0 {
		r.say("Checked: all %d bookings are in Beds24, and the next %d nights can be sold exactly where the plan leaves a room free.", len(plan.Stays), nights)
	} else if wrong == 0 {
		r.say("Checked: the next %d nights can be sold where the plan leaves a room free.", nights)
	}
}

// ---------------------------------------------------------------------------
// The plan in words
// ---------------------------------------------------------------------------

// describePlan prints the plan with its dates worked out.
func (r *run) describePlan() {
	plan := r.Plan
	r.say("")
	r.say("Property: %s (%s, %s), prices in %s", plan.Property.Name, plan.Property.City, plan.Property.Country, plan.Property.Currency)
	for _, room := range plan.Rooms {
		rooms := "1 room"
		if room.Units > 1 {
			rooms = strconv.Itoa(room.Units) + " rooms"
		}
		r.say("  %-20s %s, up to %d guests, %.0f a night", room.Name, rooms, room.MaxPeople, room.Price)
	}
	r.say("Calendar: open for sale for %d nights from %s", plan.OpenNights, plan.Day.Format(dateLayout))
	r.say("Bookings:")
	for _, stay := range plan.Stays {
		extra := ""
		if stay.Status != "" {
			extra += ", on " + stay.Status
		}
		if stay.ArrivalTime != "" {
			extra += ", arriving " + stay.ArrivalTime
		}
		guests := "1 guest"
		if n := stay.Adults + stay.Children; n != 1 {
			guests = strconv.Itoa(n) + " guests"
		}
		r.say("  %s to %s  %-20s %-14s %s%s", stay.Arrival(plan.Day), stay.Departure(plan.Day), stay.Room, stay.Guest(), guests, extra)
	}
}

// Story prints what the connector will have to say once the plan is in
// Beds24, with the dates worked out: the lines to read from when asking the
// assistant.
func Story(out io.Writer, plan Plan) {
	day := func(offset int) string { return plan.Day.AddDate(0, 0, offset).Format("Mon 2 Jan") }
	who := func(offset int, arriving bool) string {
		var names []string
		for _, stay := range plan.Stays {
			if (arriving && stay.From == offset) || (!arriving && stay.From+stay.Nights == offset) {
				names = append(names, stay.Guest())
			}
		}
		if len(names) == 0 {
			return "nobody"
		}
		return strings.Join(names, ", ")
	}
	fmt.Fprintf(out, "What the connector will show:\n")
	fmt.Fprintf(out, "  Today, %s: arriving %s; leaving %s.\n", day(0), who(0, true), who(0, false))
	fmt.Fprintf(out, "  Tomorrow, %s: arriving %s; leaving %s.\n", day(1), who(1, true), who(1, false))
	for _, stay := range plan.Stays {
		// The stay to extend: the one followed by exactly one free night.
		end := stay.From + stay.Nights
		if stay.From > 0 && plan.free(stay.Room, end) && !plan.free(stay.Room, end+1) {
			fmt.Fprintf(out, "  %s has the %s from %s and leaves on %s. The night of %s is free; the one after it is booked.\n",
				stay.Guest(), stay.Room, day(stay.From), day(end), day(end))
		}
	}
}

// ---------------------------------------------------------------------------
// Sending
// ---------------------------------------------------------------------------

// postResults is what Beds24 answers to a request that creates or changes
// several things: one result per item sent.
type postResults []struct {
	Success bool `json:"success"`
	Errors  []struct {
		Field   any `json:"field"`
		Message any `json:"message"`
	} `json:"errors"`
}

// refusal returns why item i was not accepted, or "" when it was.
func (p postResults) refusal(i int) string {
	if i >= len(p) {
		return "Beds24 gave no answer for it"
	}
	if p[i].Success {
		return ""
	}
	var reasons []string
	for _, e := range p[i].Errors {
		reason := strings.TrimSpace(fmt.Sprint(e.Message))
		if field := strings.TrimSpace(fmt.Sprint(e.Field)); field != "" && e.Field != nil {
			reason = field + ": " + reason
		}
		if reason != "" && e.Message != nil {
			reasons = append(reasons, reason)
		}
	}
	if len(reasons) == 0 {
		return "Beds24 refused and gave no reason"
	}
	return strings.Join(reasons, "; ")
}

// post sends a list of things to create or change.
func (r *run) post(ctx context.Context, path string, items []map[string]any) (postResults, error) {
	body, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("token", r.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", r.UserAgent)
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var refused struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &refused)
		return nil, &beds24.APIError{Status: resp.StatusCode, Message: strings.TrimSpace(refused.Error)}
	}
	var results postResults
	if err := json.Unmarshal(raw, &results); err != nil {
		return nil, fmt.Errorf("Beds24's answer to POST %s is not the list that was expected: %w", path, err)
	}
	return results, nil
}

// explainBeds24 turns an error from Beds24 into a sentence. With an empty
// doing it returns only the reason, for use inside another sentence.
func explainBeds24(doing string, err error) error {
	reason := err.Error()
	var apiErr *beds24.APIError
	switch {
	case beds24.IsForbidden(err) && errors.As(err, &apiErr) && apiErr.Message != "":
		reason = "Beds24 refused and gave this reason: “" + apiErr.Message + "”"
	case beds24.IsForbidden(err):
		reason = "Beds24 refused. The invite code may be missing a permission; it needs " + neededPermissions
	case beds24.IsRateLimited(err):
		reason = "the account's request limit is used up for now. Wait five minutes and run the program again"
	case errors.As(err, &apiErr) && apiErr.Message != "":
		reason = fmt.Sprintf("Beds24 answered HTTP %d: %s", apiErr.Status, apiErr.Message)
	}
	if doing == "" {
		return errors.New(reason)
	}
	return userError("%s did not work: %s.", upperFirst(doing), reason)
}

func upperFirst(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// meter counts the requests a run makes and adds up what Beds24 says they
// cost.
type meter struct {
	next     http.RoundTripper
	requests int
	credits  float64
}

func (m *meter) RoundTrip(req *http.Request) (*http.Response, error) {
	next := m.next
	if next == nil {
		next = http.DefaultTransport
	}
	m.requests++
	resp, err := next.RoundTrip(req)
	if err == nil {
		for _, name := range []string{"X-Request-Cost", "X-RequestCost"} {
			if cost, parseErr := strconv.ParseFloat(resp.Header.Get(name), 64); parseErr == nil {
				m.credits += cost
				break
			}
		}
	}
	return resp, err
}
