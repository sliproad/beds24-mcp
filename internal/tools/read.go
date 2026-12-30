package tools

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/sliproad/beds24-mcp/internal/accounts"
	"github.com/sliproad/beds24-mcp/internal/beds24"
)

// The six read tools. Each has a definition (what the model is told), an
// input type, an output type and a function. None of them changes anything.

// Limits that keep one question from spending the account's whole request
// budget, and one answer from flooding the model's context.
const (
	maxAvailabilityNights = 92 // about three months
	defaultSearchLimit    = 20
	maxSearchLimit        = 50
	maxDayList            = 100 // arrivals or departures on one day
)

// guestStatuses are the statuses of real reservations. "black" (a blocked
// period) and "inquiry" are left out of day lists and default searches.
var guestStatuses = []string{beds24.StatusConfirmed, beds24.StatusNew, beds24.StatusRequest}

// --- list_properties --------------------------------------------------------

var listProperties = definition{
	Name:  "list_properties",
	Title: "List properties",
	Description: "Lists the properties in the connected Beds24 account, each with its room types. " +
		"Use it to find the property_id and room_id that the other tools accept, and the names that belong to them.",
	Kind:  reads,
	Scope: accounts.ScopeRead,
}

type listPropertiesIn struct{}

type listPropertiesOut struct {
	Properties []PropertyOut `json:"properties"`
}

func (t *toolset) listProperties(ctx context.Context, session *accounts.Session, _ listPropertiesIn) (listPropertiesOut, error) {
	properties, err := session.Properties(ctx)
	if err != nil {
		return listPropertiesOut{}, err
	}
	out := listPropertiesOut{Properties: make([]PropertyOut, 0, len(properties))}
	for _, p := range properties {
		rooms := make([]RoomOut, 0, len(p.Rooms))
		for _, r := range p.Rooms {
			rooms = append(rooms, RoomOut{ID: r.ID, Name: r.Name, Type: r.Type, Units: r.Units, MaxGuests: r.MaxGuests})
		}
		out.Properties = append(out.Properties, PropertyOut{
			ID: p.ID, Name: p.Name, Type: p.Type, City: p.City, Country: p.Country, Currency: p.Currency,
			CheckInFrom: p.CheckInStart, CheckOutUntil: p.CheckOutEnd, Rooms: rooms,
		})
	}
	return out, nil
}

// --- get_availability -------------------------------------------------------

var getAvailability = definition{
	Name:  "get_availability",
	Title: "Get availability",
	Description: "Shows, for each room type, which nights between two dates are free and which are not, at most 92 nights. " +
		"A night is free when Beds24 has at least one unit of the room type open for sale. " +
		"A night that is not free is either booked, or closed: nobody is booked, but the night is not open for sale in the Beds24 calendar. " +
		"For a stay, first_night is the arrival date and last_night is the day before departure.",
	Kind:  reads,
	Scope: accounts.ScopeRead,
}

type getAvailabilityIn struct {
	FirstNight string `json:"first_night" jsonschema:"first night to check, written YYYY-MM-DD"`
	LastNight  string `json:"last_night" jsonschema:"last night to check, written YYYY-MM-DD. For a stay this is the day before departure"`
	PropertyID int64  `json:"property_id,omitempty" jsonschema:"only this property"`
	RoomID     int64  `json:"room_id,omitempty" jsonschema:"only this room type"`
}

type getAvailabilityOut struct {
	FirstNight string                `json:"first_night"`
	LastNight  string                `json:"last_night"`
	Nights     int                   `json:"nights" jsonschema:"number of nights checked"`
	Rooms      []roomAvailabilityOut `json:"rooms"`
}

type roomAvailabilityOut struct {
	PropertyID         int64            `json:"property_id"`
	Property           string           `json:"property,omitempty"`
	RoomID             int64            `json:"room_id"`
	Room               string           `json:"room,omitempty"`
	FreeEveryNight     bool             `json:"free_every_night" jsonschema:"true when the room type is free for the whole period"`
	FreeNights         int              `json:"free_nights" jsonschema:"how many of the checked nights are free"`
	FreePeriods        []periodOut      `json:"free_periods" jsonschema:"the free nights, as runs of consecutive nights"`
	UnavailablePeriods []unavailableOut `json:"unavailable_periods" jsonschema:"the nights that are not free, as runs of consecutive nights with the same reason"`
}

type periodOut struct {
	FirstNight string `json:"first_night"`
	LastNight  string `json:"last_night"`
	Nights     int    `json:"nights"`
}

type unavailableOut struct {
	periodOut
	Reason nightState `json:"reason" jsonschema:"booked: every unit has a booking. closed: no booking, but not open for sale in the Beds24 calendar. unavailable: not available, and Beds24 did not say why. no_data: Beds24 gave no answer for these nights; it reports from today on"`
}

// nightState is what the connector knows about one night of one room type.
type nightState string

const (
	// nightFree: Beds24 has at least one unit open for sale.
	nightFree nightState = "free"
	// nightBooked: not available, and every unit has a booking.
	nightBooked nightState = "booked"
	// nightClosed: not available although a unit has no booking. The night
	// is not open for sale in the Beds24 calendar. A new account looks like
	// this on every night until its calendar is set up.
	nightClosed nightState = "closed"
	// nightUnavailable: not available, and the reason could not be read.
	nightUnavailable nightState = "unavailable"
	// nightNoData: Beds24 said nothing about this night. It reports from
	// today on, so this is what a date in the past looks like.
	nightNoData nightState = "no_data"
)

// stateOf works out the state of one night from Beds24's two answers.
//
// Availability is the answer that counts: a night is free only when Beds24
// says it can be sold. Occupancy is only used to explain a "no". It may be
// nil (it comes from an endpoint Beds24 marks as beta, and the connector
// carries on without it), and then the explanation is simply missing.
func stateOf(night string, availability beds24.RoomAvailability, occupancy *beds24.RoomOccupancy, units int) nightState {
	free, known := availability.Free[night]
	switch {
	case !known:
		return nightNoData
	case free:
		return nightFree
	case occupancy == nil:
		return nightUnavailable
	}
	booked, known := occupancy.Booked[night]
	if !known {
		return nightUnavailable
	}
	if occupancy.Units > 0 {
		units = occupancy.Units
	}
	if booked >= max(units, 1) {
		return nightBooked
	}
	return nightClosed
}

// occupancyByRoom asks Beds24 how many bookings each room has per night and
// indexes the answer by room id. A failure is logged and answered with an
// empty index: the caller then reports "unavailable" without a reason, which
// is less helpful but never wrong.
func (t *toolset) occupancyByRoom(ctx context.Context, session *accounts.Session, query beds24.AvailabilityQuery) map[int64]*beds24.RoomOccupancy {
	index := map[int64]*beds24.RoomOccupancy{}
	rooms, err := session.Occupancy(ctx, query)
	if err != nil {
		t.Logger.Warn("reading room occupancy; continuing without it", "account_id", session.AccountID(), "error", err)
		return index
	}
	for i := range rooms {
		index[rooms[i].RoomID] = &rooms[i]
	}
	return index
}

func (t *toolset) getAvailability(ctx context.Context, session *accounts.Session, in getAvailabilityIn) (getAvailabilityOut, error) {
	first, err := parseDate("first_night", in.FirstNight)
	if err != nil {
		return getAvailabilityOut{}, err
	}
	last, err := parseDate("last_night", in.LastNight)
	if err != nil {
		return getAvailabilityOut{}, err
	}
	if last.Before(first) {
		return getAvailabilityOut{}, refuse("last_night (%s) is before first_night (%s).", in.LastNight, in.FirstNight)
	}
	// "nights" takes an exclusive end, so add a day to include last_night.
	checked := nights(first, last.AddDate(0, 0, 1))
	if len(checked) > maxAvailabilityNights {
		return getAvailabilityOut{}, refuse("That is %d nights. Ask for at most %d nights at a time.", len(checked), maxAvailabilityNights)
	}

	query := beds24.AvailabilityQuery{FirstNight: checked[0], LastNight: checked[len(checked)-1]}
	if in.PropertyID != 0 {
		query.PropertyIDs = []int64{in.PropertyID}
	}
	if in.RoomID != 0 {
		query.RoomIDs = []int64{in.RoomID}
	}
	rooms, err := session.Availability(ctx, query)
	if err != nil {
		return getAvailabilityOut{}, err
	}
	names, err := directoryFor(ctx, session)
	if err != nil {
		return getAvailabilityOut{}, err
	}

	// The second question, "why not?", is only asked when some night is
	// not free. It costs a request, and most answers do not need it.
	occupancy := map[int64]*beds24.RoomOccupancy{}
	if anyNightNotFree(checked, rooms) {
		occupancy = t.occupancyByRoom(ctx, session, query)
	}

	out := getAvailabilityOut{
		FirstNight: checked[0],
		LastNight:  checked[len(checked)-1],
		Nights:     len(checked),
		Rooms:      make([]roomAvailabilityOut, 0, len(rooms)),
	}
	for _, room := range rooms {
		known := names.rooms[room.RoomID]
		name := room.Name
		if known.Name != "" {
			name = known.Name
		}
		free, unavailable := periodsOf(checked, func(night string) nightState {
			return stateOf(night, room, occupancy[room.RoomID], known.Units)
		})
		freeNights := 0
		for _, period := range free {
			freeNights += period.Nights
		}
		out.Rooms = append(out.Rooms, roomAvailabilityOut{
			PropertyID:         room.PropertyID,
			Property:           names.properties[room.PropertyID].Name,
			RoomID:             room.RoomID,
			Room:               name,
			FreeEveryNight:     freeNights == len(checked),
			FreeNights:         freeNights,
			FreePeriods:        free,
			UnavailablePeriods: unavailable,
		})
	}
	return out, nil
}

// anyNightNotFree reports whether Beds24 said "not available" for at least
// one of the checked nights of at least one room.
func anyNightNotFree(checked []string, rooms []beds24.RoomAvailability) bool {
	for _, room := range rooms {
		for _, night := range checked {
			if free, known := room.Free[night]; known && !free {
				return true
			}
		}
	}
	return false
}

// periodsOf groups nights into runs of consecutive nights in the same state.
// A list of periods is far shorter than a list of every date, and it is how
// a person would say it: "free from the 3rd to the 9th, booked on the 10th".
//
// Only a night that Beds24 positively reported as available counts as free.
// When in doubt, the connector must not promise a room.
func periodsOf(checked []string, state func(night string) nightState) (free []periodOut, unavailable []unavailableOut) {
	free, unavailable = []periodOut{}, []unavailableOut{}
	for _, night := range checked {
		current := state(night)
		if current == nightFree {
			if n := len(free); n > 0 && nightsBetween(free[n-1].LastNight, night) == 1 {
				free[n-1].LastNight = night
				free[n-1].Nights++
				continue
			}
			free = append(free, periodOut{FirstNight: night, LastNight: night, Nights: 1})
			continue
		}
		if n := len(unavailable); n > 0 && unavailable[n-1].Reason == current && nightsBetween(unavailable[n-1].LastNight, night) == 1 {
			unavailable[n-1].LastNight = night
			unavailable[n-1].Nights++
			continue
		}
		unavailable = append(unavailable, unavailableOut{
			periodOut: periodOut{FirstNight: night, LastNight: night, Nights: 1},
			Reason:    current,
		})
	}
	return free, unavailable
}

// --- list_arrivals_departures -----------------------------------------------

var listArrivalsDepartures = definition{
	Name:  "list_arrivals_departures",
	Title: "List arrivals and departures",
	Description: "Lists the guests arriving and the guests departing on one date. " +
		"Cancelled bookings and blocked periods are left out.",
	Kind:  reads,
	Scope: accounts.ScopeRead,
}

type listArrivalsDeparturesIn struct {
	Date       string `json:"date" jsonschema:"the day to look at, written YYYY-MM-DD, in the property's own time zone"`
	PropertyID int64  `json:"property_id,omitempty" jsonschema:"only this property"`
}

type listArrivalsDeparturesOut struct {
	Date       string       `json:"date"`
	Arrivals   []BookingOut `json:"arrivals"`
	Departures []BookingOut `json:"departures"`
	Truncated  bool         `json:"truncated,omitempty" jsonschema:"true when a list was cut off because the day has more bookings than one answer holds"`
}

func (t *toolset) listArrivalsDepartures(ctx context.Context, session *accounts.Session, in listArrivalsDeparturesIn) (listArrivalsDeparturesOut, error) {
	day, err := parseDate("date", in.Date)
	if err != nil {
		return listArrivalsDeparturesOut{}, err
	}
	date := day.Format(dateLayout)

	var propertyIDs []int64
	if in.PropertyID != 0 {
		propertyIDs = []int64{in.PropertyID}
	}
	arrivals, moreArrivals, err := session.Bookings(ctx, beds24.BookingQuery{
		Arrival: date, PropertyIDs: propertyIDs, Statuses: guestStatuses,
	}, maxDayList)
	if err != nil {
		return listArrivalsDeparturesOut{}, err
	}
	departures, moreDepartures, err := session.Bookings(ctx, beds24.BookingQuery{
		Departure: date, PropertyIDs: propertyIDs, Statuses: guestStatuses,
	}, maxDayList)
	if err != nil {
		return listArrivalsDeparturesOut{}, err
	}
	names, err := directoryFor(ctx, session)
	if err != nil {
		return listArrivalsDeparturesOut{}, err
	}
	return listArrivalsDeparturesOut{
		Date:       date,
		Arrivals:   names.summaries(arrivals),
		Departures: names.summaries(departures),
		Truncated:  moreArrivals || moreDepartures,
	}, nil
}

// --- get_booking ------------------------------------------------------------

var getBooking = definition{
	Name:        "get_booking",
	Title:       "Get booking",
	Description: "Returns one booking by its Beds24 booking id: guest name, dates, room, status and notes, and the price when the connection is allowed to see prices.",
	Kind:        reads,
	Scope:       accounts.ScopeRead,
}

type getBookingIn struct {
	BookingID int64 `json:"booking_id" jsonschema:"Beds24 id of the booking"`
}

func (t *toolset) getBooking(ctx context.Context, session *accounts.Session, in getBookingIn) (BookingDetailOut, error) {
	booking, err := t.findBooking(ctx, session, in.BookingID)
	if err != nil {
		return BookingDetailOut{}, err
	}
	names, err := directoryFor(ctx, session)
	if err != nil {
		return BookingDetailOut{}, err
	}
	return names.detail(booking), nil
}

// findBooking loads a booking and turns "not there" into a message the
// assistant can act on. The write tools use it too.
func (t *toolset) findBooking(ctx context.Context, session *accounts.Session, id int64) (beds24.Booking, error) {
	if id <= 0 {
		return beds24.Booking{}, refuse("booking_id must be the positive number Beds24 gives a booking. Got %d.", id)
	}
	booking, err := session.Booking(ctx, id)
	if errors.Is(err, accounts.ErrBookingNotFound) {
		// The same answer whether the booking does not exist at all or
		// belongs to another Beds24 account: this account cannot see it.
		return beds24.Booking{}, refuse("There is no booking %d in this Beds24 account. Use search_bookings to find the right id.", id)
	}
	return booking, err
}

// --- search_bookings --------------------------------------------------------

var searchBookings = definition{
	Name:  "search_bookings",
	Title: "Search bookings",
	Description: "Finds bookings by guest name, by arrival or departure dates, by property and by status. " +
		"Every filter is optional. Without any date, only upcoming and current bookings are searched. " +
		"Without a status, cancelled bookings and blocked periods are left out.",
	Kind:  reads,
	Scope: accounts.ScopeRead,
}

type searchBookingsIn struct {
	GuestName     string `json:"guest_name,omitempty" jsonschema:"all or part of the guest's name"`
	ArrivalFrom   string `json:"arrival_from,omitempty" jsonschema:"arriving on or after this date, YYYY-MM-DD"`
	ArrivalTo     string `json:"arrival_to,omitempty" jsonschema:"arriving on or before this date, YYYY-MM-DD"`
	DepartureFrom string `json:"departure_from,omitempty" jsonschema:"departing on or after this date, YYYY-MM-DD"`
	DepartureTo   string `json:"departure_to,omitempty" jsonschema:"departing on or before this date, YYYY-MM-DD"`
	PropertyID    int64  `json:"property_id,omitempty" jsonschema:"only this property"`
	Status        string `json:"status,omitempty" jsonschema:"only this status: confirmed, new, request, cancelled or inquiry"`
	Limit         int    `json:"limit,omitempty" jsonschema:"how many bookings to return at most, from 1 to 50. The default is 20"`
}

type searchBookingsOut struct {
	Bookings      []BookingOut `json:"bookings"`
	Returned      int          `json:"returned"`
	MoreAvailable bool         `json:"more_available" jsonschema:"true when more bookings match than were returned. Narrow the search to see them"`
	Note          string       `json:"note,omitempty" jsonschema:"says which period was searched when the request gave no dates"`
}

func (t *toolset) searchBookings(ctx context.Context, session *accounts.Session, in searchBookingsIn) (searchBookingsOut, error) {
	query := beds24.BookingQuery{Search: strings.TrimSpace(in.GuestName), Statuses: guestStatuses}

	// Each date is optional, but when given it must be a date. Passing a
	// typo on to Beds24 would return an unfiltered list that looks like a
	// real answer.
	for _, field := range []struct {
		name, value string
		target      *string
	}{
		{"arrival_from", in.ArrivalFrom, &query.ArrivalFrom},
		{"arrival_to", in.ArrivalTo, &query.ArrivalTo},
		{"departure_from", in.DepartureFrom, &query.DepartureFrom},
		{"departure_to", in.DepartureTo, &query.DepartureTo},
	} {
		if strings.TrimSpace(field.value) == "" {
			continue
		}
		day, err := parseDate(field.name, field.value)
		if err != nil {
			return searchBookingsOut{}, err
		}
		*field.target = day.Format(dateLayout)
	}
	if query.ArrivalFrom != "" && query.ArrivalTo != "" && query.ArrivalTo < query.ArrivalFrom {
		return searchBookingsOut{}, refuse("arrival_to (%s) is before arrival_from (%s).", query.ArrivalTo, query.ArrivalFrom)
	}
	if query.DepartureFrom != "" && query.DepartureTo != "" && query.DepartureTo < query.DepartureFrom {
		return searchBookingsOut{}, refuse("departure_to (%s) is before departure_from (%s).", query.DepartureTo, query.DepartureFrom)
	}

	// With no date at all, Beds24 itself would decide what to return, and
	// its choice ("upcoming bookings") leaves out guests who have already
	// arrived: asking for "the Horvat booking" on the second day of the stay
	// would find nothing. So the connector states the period itself: every
	// stay that has not ended yet.
	//
	// "Yesterday" by the server's clock (UTC) is used instead of "today"
	// because the property may be anywhere in the world, where it can still
	// be the day before. The cost is that a guest who left yesterday may be
	// included, which is harmless.
	note := ""
	if query.ArrivalFrom == "" && query.ArrivalTo == "" && query.DepartureFrom == "" && query.DepartureTo == "" {
		query.DepartureFrom = t.Now().UTC().AddDate(0, 0, -1).Format(dateLayout)
		note = "No dates were given, so only current and upcoming stays were searched (departure on " + query.DepartureFrom + " or later). Give dates to search earlier stays."
	}

	if status := strings.ToLower(strings.TrimSpace(in.Status)); status != "" {
		allowed := []string{beds24.StatusConfirmed, beds24.StatusNew, beds24.StatusRequest, beds24.StatusCancelled, beds24.StatusInquiry}
		if !slices.Contains(allowed, status) {
			return searchBookingsOut{}, refuse("status must be one of: %s. Got %q.", strings.Join(allowed, ", "), in.Status)
		}
		query.Statuses = []string{status}
	}
	if in.PropertyID != 0 {
		query.PropertyIDs = []int64{in.PropertyID}
	}

	limit := in.Limit
	switch {
	case limit == 0:
		limit = defaultSearchLimit
	case limit < 1 || limit > maxSearchLimit:
		return searchBookingsOut{}, refuse("limit must be between 1 and %d. Got %d.", maxSearchLimit, in.Limit)
	}

	bookings, more, err := session.Bookings(ctx, query, limit)
	if err != nil {
		return searchBookingsOut{}, err
	}
	names, err := directoryFor(ctx, session)
	if err != nil {
		return searchBookingsOut{}, err
	}
	found := names.summaries(bookings)
	return searchBookingsOut{Bookings: found, Returned: len(found), MoreAvailable: more, Note: note}, nil
}

// --- show_bookings ------------------------------------------------------------

// show_bookings answers the question a front desk asks most: who is here
// during these days? search_bookings cannot say that in one step, because
// it filters by the day a guest arrives or leaves, and a guest who arrived
// last week and leaves next week does neither inside this week.
//
// It is also the tool whose result the connector's view draws as a chart
// (see view.go): rooms down the side, nights across, one bar per stay. The
// list of rooms in the result is there for that chart, so that a room nobody
// has booked still gets its empty row.
var showBookings = definition{
	Name:  "show_bookings",
	Title: "Show bookings in a period",
	Description: "Lists every booking that has at least one night between two dates, at most 92 nights: guests who arrive, stay or leave in that period. " +
		"Use it for questions about a span of days, such as who is staying this week or what is booked for the weekend. " +
		"Cancelled bookings and blocked periods are left out. " +
		"In apps that display this connector's views, the person also sees the result as a chart of rooms and nights.",
	Kind:  reads,
	Scope: accounts.ScopeRead,
	View:  true,
	// The view can ask for the same period again, when a conversation is
	// opened later and the app no longer has the result.
	FromView: true,
}

type showBookingsIn struct {
	FirstNight string `json:"first_night" jsonschema:"first night of the period, written YYYY-MM-DD"`
	LastNight  string `json:"last_night" jsonschema:"last night of the period, written YYYY-MM-DD. For one day, give the same date as first_night"`
	PropertyID int64  `json:"property_id,omitempty" jsonschema:"only this property"`
}

type showBookingsOut struct {
	FirstNight    string          `json:"first_night"`
	LastNight     string          `json:"last_night"`
	Nights        int             `json:"nights" jsonschema:"number of nights in the period"`
	Bookings      []BookingOut    `json:"bookings" jsonschema:"the bookings with a night in the period, earliest arrival first"`
	Returned      int             `json:"returned"`
	MoreAvailable bool            `json:"more_available" jsonschema:"true when more bookings match than were returned. Ask for a shorter period to see them"`
	Rooms         []periodRoomOut `json:"rooms" jsonschema:"every room type the period was looked up for, including those with no booking in it"`
}

// periodRoomOut is one row of the chart: a room type, with the property it
// belongs to.
type periodRoomOut struct {
	PropertyID int64  `json:"property_id"`
	Property   string `json:"property,omitempty" jsonschema:"name of the property"`
	RoomID     int64  `json:"room_id"`
	Room       string `json:"room,omitempty" jsonschema:"name of the room type"`
	Units      int    `json:"units" jsonschema:"how many identical units of this room type exist"`
}

func (t *toolset) showBookings(ctx context.Context, session *accounts.Session, in showBookingsIn) (showBookingsOut, error) {
	first, err := parseDate("first_night", in.FirstNight)
	if err != nil {
		return showBookingsOut{}, err
	}
	last, err := parseDate("last_night", in.LastNight)
	if err != nil {
		return showBookingsOut{}, err
	}
	if last.Before(first) {
		return showBookingsOut{}, refuse("last_night (%s) is before first_night (%s).", in.LastNight, in.FirstNight)
	}
	period := nights(first, last.AddDate(0, 0, 1))
	if len(period) > maxAvailabilityNights {
		return showBookingsOut{}, refuse("That is %d nights. Ask for at most %d nights at a time.", len(period), maxAvailabilityNights)
	}

	// A stay has a night in the period when it starts on or before the last
	// night and ends after the first one. The day a guest leaves is not a
	// night of the stay, so "ends after the first night" is "departs on the
	// following day or later". Beds24's date filters include both ends.
	query := beds24.BookingQuery{
		ArrivalTo:     last.Format(dateLayout),
		DepartureFrom: first.AddDate(0, 0, 1).Format(dateLayout),
		Statuses:      guestStatuses,
	}
	if in.PropertyID != 0 {
		query.PropertyIDs = []int64{in.PropertyID}
	}
	bookings, more, err := session.Bookings(ctx, query, maxSearchLimit)
	if err != nil {
		return showBookingsOut{}, err
	}
	names, err := directoryFor(ctx, session)
	if err != nil {
		return showBookingsOut{}, err
	}
	found := names.summaries(bookings)
	// The order Beds24 lists bookings in is not documented. A table needs a
	// steady one: by arrival, then by room, then by id.
	slices.SortStableFunc(found, func(a, b BookingOut) int {
		return cmp.Or(
			strings.Compare(a.Arrival, b.Arrival),
			strings.Compare(a.Room, b.Room),
			cmp.Compare(a.ID, b.ID),
		)
	})
	return showBookingsOut{
		FirstNight:    period[0],
		LastNight:     period[len(period)-1],
		Nights:        len(period),
		Bookings:      found,
		Returned:      len(found),
		MoreAvailable: more,
		Rooms:         names.periodRooms(in.PropertyID),
	}, nil
}

// periodRooms lists the room types a period was looked up for: those of one
// property, or of every property when propertyID is 0. They come in the
// order Beds24 lists them, which is the order the owner knows them in.
func (d directory) periodRooms(propertyID int64) []periodRoomOut {
	rooms := []periodRoomOut{}
	for _, property := range d.ordered {
		if propertyID != 0 && property.ID != propertyID {
			continue
		}
		for _, room := range property.Rooms {
			rooms = append(rooms, periodRoomOut{
				PropertyID: property.ID, Property: property.Name,
				RoomID: room.ID, Room: room.Name, Units: max(room.Units, 1),
			})
		}
	}
	return rooms
}
