// Package beds24test is a stand-in for the Beds24 API that runs in memory.
//
// The tests use it in place of the real API. That makes them fast and
// repeatable, lets them run where there is no network (the sandbox, CI), and
// lets them try what must never be tried on a real account: a second
// account's data, writes that have to be refused, a booking that changes
// between two calls.
//
// It is not a toy with made-up behaviour. Each endpoint follows the Beds24
// API description (apiV2.yaml) and what a live trial account returned on
// 28 and 29 December 2026:
//
//   - the header names, the envelope around lists, the 401 "Token not valid"
//   - a list of bookings without dates or ids leaves out every guest who has
//     already arrived ("upcoming bookings only")
//   - date filters include both of their ends
//   - a booking carries a price only for a token with the
//     "bookings-financial" permission
//   - "available" means open for sale: a night can be unavailable although
//     nobody is booked, and nights in the past are not reported at all
//
// Where the fake had to assume something the documentation does not say, a
// comment says so, and the assumption is the stricter one.
//
// The connector itself only reads, and changes the dates or notes of a
// booking that exists. Three more calls are answered only when AllowSetup is
// switched on: creating a property and its room types, opening the calendar
// for sale, and creating a booking. They exist for the program that fills an
// empty test account with invented data (package demodata). Unlike the rest,
// they follow the API description alone: none of them has been seen on the
// live API.
//
// It plugs in as the transport of an http.Client, so no port is opened:
//
//	fake := beds24test.New(time.Now)
//	client := beds24.New("https://api.beds24.test/v2", fake.HTTPClient(), "test")
package beds24test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AllScopes is what an invite code grants when a test does not say
// otherwise: the permissions the connector's connect page asks for.
var AllScopes = []string{"read:bookings", "write:bookings", "read:bookings-personal", "read:inventory", "read:properties"}

// Financial is the extra permission that makes Beds24 include prices.
const Financial = "read:bookings-financial"

// Property, Room and Booking are the fake's data. They carry only the fields
// the connector reads.
type Property struct {
	ID       int64
	Name     string
	Type     string
	City     string
	Country  string
	Currency string
	Rooms    []Room
}

type Room struct {
	ID        int64
	Name      string
	Type      string
	Units     int // how many identical units; 0 is treated as 1
	MaxGuests int
}

type Booking struct {
	ID          int64 // assigned by AddBooking when 0
	RoomID      int64
	Status      string // "confirmed" when empty
	Arrival     string // YYYY-MM-DD
	Departure   string
	FirstName   string
	LastName    string
	Adults      int
	Children    int
	Price       float64
	ArrivalTime string
	Notes       string
	Comments    string
	Channel     string
	APISource   string
}

// Fake is an in-memory Beds24. Create one with New. It is safe for use from
// several goroutines.
type Fake struct {
	// PageSize is how many list items one page holds. Lower it in a test to
	// exercise paging. The default is 100.
	PageSize int
	// Intercept, when set, sees every request first. Returning a response
	// answers the request with it; returning nil lets the fake carry on. Use
	// it to simulate outages and rate limiting.
	Intercept func(*http.Request) *http.Response
	// AllowSetup switches on the three calls that only the demo-data program
	// makes: creating properties and room types, opening the calendar, and
	// creating bookings. It is off by default so that the connector's own
	// tests notice at once if the connector ever asked for one of them.
	AllowSetup bool

	now func() time.Time

	mu        sync.Mutex
	accounts  map[int64]*account     // by owner id
	invites   map[string]credential  // one-time invite codes
	refresh   map[string]credential  // refresh tokens
	access    map[string]accessToken // access tokens
	nextID    int64
	sequence  int
	writes    int
	calls     []string
	remaining float64
}

type account struct {
	properties []Property
	bookings   map[int64]*Booking
	// closed holds the nights a room is not open for sale although it may
	// have no booking: room id -> set of dates.
	closed map[int64]map[string]bool
	// A brand-new Beds24 account sells nothing until its calendar is set up:
	// every night of every room is closed. unopened says that this account
	// is in that state, and opened holds the nights that have since been
	// opened through the calendar: room id -> date -> units for sale.
	unopened bool
	opened   map[int64]map[string]int
}

type credential struct {
	owner  int64
	scopes []string
}

type accessToken struct {
	credential
	expires time.Time
	// refresh is the refresh token this access token was made from. Deleting
	// that refresh token ends this access token too, and no other.
	refresh string
}

// New returns an empty fake. now is its clock.
func New(now func() time.Time) *Fake {
	return &Fake{
		PageSize:  100,
		now:       now,
		accounts:  make(map[int64]*account),
		invites:   make(map[string]credential),
		refresh:   make(map[string]credential),
		access:    make(map[string]accessToken),
		nextID:    70_000_000,
		remaining: 100,
	}
}

// HTTPClient returns a client whose every request is answered by the fake.
func (f *Fake) HTTPClient() *http.Client { return &http.Client{Transport: f} }

// AddAccount creates a Beds24 account with the given properties. Its rooms
// are open for sale on every night, like an account that has been in use.
func (f *Fake) AddAccount(owner int64, properties ...Property) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[owner] = &account{properties: properties, bookings: make(map[int64]*Booking), closed: make(map[int64]map[string]bool)}
}

// AddNewAccount creates a Beds24 account as it is on the day somebody signs
// up: with the given properties, and with every night of every room closed
// for sale until the calendar opens it. This was seen on the live API on 28
// December 2026.
func (f *Fake) AddNewAccount(owner int64, properties ...Property) {
	f.AddAccount(owner, properties...)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[owner].unopened = true
	f.accounts[owner].opened = make(map[int64]map[string]int)
}

// Properties returns an account's properties as they are now.
func (f *Fake) Properties(owner int64) []Property {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Property, 0, len(f.accounts[owner].properties))
	for _, p := range f.accounts[owner].properties {
		p.Rooms = slices.Clone(p.Rooms)
		out = append(out, p)
	}
	return out
}

// Bookings returns every booking of an account, ordered by arrival.
func (f *Fake) Bookings(owner int64) []Booking {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Booking, 0, len(f.accounts[owner].bookings))
	for _, b := range f.accounts[owner].bookings {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Arrival != out[j].Arrival {
			return out[i].Arrival < out[j].Arrival
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// CloseForSale marks nights (both ends included) on which a room cannot be
// sold although nobody may be booked, as an owner does in the Beds24
// calendar. A brand-new Beds24 account looks like this on every night.
func (f *Fake) CloseForSale(owner, roomID int64, firstNight, lastNight string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	first, err1 := time.Parse("2006-01-02", firstNight)
	last, err2 := time.Parse("2006-01-02", lastNight)
	if err1 != nil || err2 != nil {
		panic("beds24test: CloseForSale needs dates written YYYY-MM-DD")
	}
	closed := f.accounts[owner].closed
	if closed[roomID] == nil {
		closed[roomID] = map[string]bool{}
	}
	for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
		closed[roomID][day.Format("2006-01-02")] = true
	}
}

// AddBooking adds a booking to an account and returns its id.
func (f *Fake) AddBooking(owner int64, b Booking) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b.ID == 0 {
		f.nextID++
		b.ID = f.nextID
	}
	if b.Status == "" {
		b.Status = "confirmed"
	}
	f.accounts[owner].bookings[b.ID] = &b
	return b.ID
}

// Booking returns a booking as it is now.
func (f *Fake) Booking(owner, id int64) (Booking, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.accounts[owner].bookings[id]
	if !ok {
		return Booking{}, false
	}
	return *b, true
}

// Edit changes a booking directly, the way a member of staff working in
// Beds24 would while an assistant is busy with the same booking.
func (f *Fake) Edit(owner, id int64, edit func(*Booking)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(f.accounts[owner].bookings[id])
}

// InviteCode creates a one-time invite code for an account. With no scopes
// it grants AllScopes.
func (f *Fake) InviteCode(owner int64, scopes ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(scopes) == 0 {
		scopes = AllScopes
	}
	code := f.newSecret("invite")
	f.invites[code] = credential{owner: owner, scopes: scopes}
	return code
}

// Writes returns how many times booking data was changed through the API.
// The safety tests assert that a refused write leaves this number alone.
func (f *Fake) Writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

// Calls returns every request made so far, as "METHOD /path".
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// RefreshTokens returns how many refresh tokens are alive. A disconnect is
// supposed to bring an account's count back to zero.
func (f *Fake) RefreshTokens() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.refresh)
}

// ExpireAccessTokens makes every access token invalid at once, as if 24
// hours had passed or the owner had removed them.
func (f *Fake) ExpireAccessTokens() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.access)
}

// RoundTrip answers one HTTP request. It makes Fake an http.RoundTripper.
func (f *Fake) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.Intercept != nil {
		if resp := f.Intercept(req); resp != nil {
			resp.Request = req
			return resp, nil
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	path := strings.TrimPrefix(req.URL.Path, "/v2")
	f.calls = append(f.calls, req.Method+" "+path)

	switch req.Method + " " + path {
	case "GET /authentication/setup":
		return f.setup(req), nil
	case "GET /authentication/token":
		return f.token(req), nil
	case "DELETE /authentication/token":
		return f.deleteToken(req), nil
	case "GET /authentication/details":
		return f.details(req), nil
	case "GET /properties":
		return f.withAccount(req, "read:properties", f.properties), nil
	case "GET /bookings":
		return f.withAccount(req, "read:bookings", f.listBookings), nil
	case "POST /bookings":
		return f.withAccount(req, "write:bookings", f.postBookings), nil
	case "GET /inventory/rooms/availability":
		return f.withAccount(req, "read:inventory", f.availability), nil
	case "GET /inventory/rooms/unitBookings":
		return f.withAccount(req, "read:inventory", f.unitBookings), nil
	}
	// The calls of the demo-data program, when allowed.
	if f.AllowSetup {
		switch req.Method + " " + path {
		case "POST /properties":
			return f.withAccount(req, "write:properties", f.postProperties), nil
		case "POST /inventory/rooms/calendar":
			return f.withAccount(req, "write:inventory", f.postCalendar), nil
		}
	}
	return f.respond(req, http.StatusNotFound, errorBody(404, "Not found")), nil
}

// --- authentication ---------------------------------------------------------

func (f *Fake) setup(req *http.Request) *http.Response {
	code := req.Header.Get("code")
	cred, ok := f.invites[code]
	if !ok {
		return f.respond(req, http.StatusUnauthorized, errorBody(401, "Token not valid"))
	}
	// Assumption: an invite code works once. Beds24's documentation only
	// says that a code expires after 24 hours; single use is the stricter
	// reading, and the connector must cope with it.
	delete(f.invites, code)
	refresh := f.newSecret("refresh")
	f.refresh[refresh] = cred
	return f.respond(req, http.StatusOK, map[string]any{
		"token": f.newAccess(cred, refresh), "expiresIn": 86400, "refreshToken": refresh,
	})
}

func (f *Fake) token(req *http.Request) *http.Response {
	refresh := req.Header.Get("refreshToken")
	cred, ok := f.refresh[refresh]
	if !ok {
		return f.respond(req, http.StatusUnauthorized, errorBody(401, "Token not valid"))
	}
	return f.respond(req, http.StatusOK, map[string]any{"token": f.newAccess(cred, refresh), "expiresIn": 86400})
}

func (f *Fake) deleteToken(req *http.Request) *http.Response {
	refresh := req.Header.Get("refreshToken")
	if _, ok := f.refresh[refresh]; !ok {
		return f.respond(req, http.StatusUnauthorized, errorBody(401, "Token not valid"))
	}
	delete(f.refresh, refresh)
	// Deleting a refresh token also ends the access tokens made from it.
	// Tokens from the account's other invite codes are not affected.
	for token, access := range f.access {
		if access.refresh == refresh {
			delete(f.access, token)
		}
	}
	return f.respond(req, http.StatusOK, map[string]any{"success": true})
}

func (f *Fake) details(req *http.Request) *http.Response {
	access, ok := f.access[req.Header.Get("token")]
	if !ok || !f.now().Before(access.expires) {
		// The live API answers 200 here even for a token it does not know.
		return f.respond(req, http.StatusOK, map[string]any{"validToken": false})
	}
	return f.respond(req, http.StatusOK, map[string]any{
		"validToken": true,
		"token": map[string]any{
			"ownerId": access.owner, "expiresIn": 86400, "scopes": access.scopes,
			"deviceName": "", "linkedProperties": false, "onlyPropertyId": nil,
		},
	})
}

func (f *Fake) newAccess(cred credential, refresh string) string {
	token := f.newSecret("access")
	f.access[token] = accessToken{credential: cred, expires: f.now().Add(24 * time.Hour), refresh: refresh}
	return token
}

// newSecret returns a value that is unique within this fake. Real Beds24
// tokens are random; for a test, unique and readable is better.
func (f *Fake) newSecret(kind string) string {
	f.sequence++
	return fmt.Sprintf("fake-%s-%04d", kind, f.sequence)
}

// withAccount checks the access token and its permission, then runs the
// handler for the token's own account. This is the isolation the connector
// relies on: an access token only ever reaches the account it was issued
// for.
func (f *Fake) withAccount(req *http.Request, scope string, handle func(*http.Request, *account, credential) *http.Response) *http.Response {
	token := req.Header.Get("token")
	if token == "" {
		return f.respond(req, http.StatusUnauthorized, errorBody(401, "Token is missing"))
	}
	access, ok := f.access[token]
	if !ok || !f.now().Before(access.expires) {
		return f.respond(req, http.StatusUnauthorized, errorBody(401, "Token not valid"))
	}
	if !slices.Contains(access.scopes, scope) {
		return f.respond(req, http.StatusForbidden, errorBody(403, "Token does not have the required scope: "+scope))
	}
	return handle(req, f.accounts[access.owner], access.credential)
}

// --- data -------------------------------------------------------------------

func (f *Fake) properties(req *http.Request, acct *account, _ credential) *http.Response {
	data := make([]map[string]any, 0, len(acct.properties))
	for _, p := range acct.properties {
		rooms := make([]map[string]any, 0, len(p.Rooms))
		for _, r := range p.Rooms {
			rooms = append(rooms, map[string]any{
				"id": r.ID, "propertyId": p.ID, "name": r.Name, "roomType": r.Type,
				"qty": units(r), "maxPeople": r.MaxGuests,
				// Present in the real answer and null there too; it checks
				// that the client copes with nulls.
				"maxAdult": nil,
			})
		}
		item := map[string]any{
			"id": p.ID, "name": p.Name, "propertyType": p.Type, "currency": p.Currency,
			"city": p.City, "country": p.Country,
			"checkInStart": "16:00", "checkInEnd": "24:00", "checkOutEnd": "10:00",
		}
		// The real API lists rooms only when asked to.
		if req.URL.Query().Get("includeAllRooms") == "true" {
			item["roomTypes"] = rooms
		}
		data = append(data, item)
	}
	return f.respond(req, http.StatusOK, f.page(req, "property", data))
}

func (f *Fake) listBookings(req *http.Request, acct *account, cred credential) *http.Response {
	q := req.URL.Query()
	statuses := q["status"]
	if len(statuses) == 0 {
		// The documented default: everything except cancelled.
		statuses = []string{"confirmed", "request", "new", "black", "inquiry"}
	}
	// "By default only upcoming bookings will be returned." Observed on the
	// live API: a guest who arrived two days ago and leaves today is left
	// out, whatever the status filter or search text, unless the request
	// names a date or the booking's id. So "upcoming" is taken to mean "has
	// not arrived yet".
	chosen := len(q["id"]) > 0
	for _, name := range []string{"arrival", "arrivalFrom", "arrivalTo", "departure", "departureFrom", "departureTo"} {
		if q.Get(name) != "" {
			chosen = true
		}
	}
	today := f.now().UTC().Format("2006-01-02")
	personal := slices.Contains(cred.scopes, "read:bookings-personal")
	financial := slices.Contains(cred.scopes, Financial)

	var matches []*Booking
	for _, b := range acct.bookings {
		room, propertyID := acct.room(b.RoomID)
		switch {
		case !slices.Contains(statuses, b.Status),
			len(q["id"]) > 0 && !slices.Contains(q["id"], strconv.FormatInt(b.ID, 10)),
			len(q["roomId"]) > 0 && !slices.Contains(q["roomId"], strconv.FormatInt(room.ID, 10)),
			len(q["propertyId"]) > 0 && !slices.Contains(q["propertyId"], strconv.FormatInt(propertyID, 10)),
			q.Get("arrival") != "" && b.Arrival != q.Get("arrival"),
			q.Get("arrivalFrom") != "" && b.Arrival < q.Get("arrivalFrom"),
			q.Get("arrivalTo") != "" && b.Arrival > q.Get("arrivalTo"),
			q.Get("departure") != "" && b.Departure != q.Get("departure"),
			q.Get("departureFrom") != "" && b.Departure < q.Get("departureFrom"),
			q.Get("departureTo") != "" && b.Departure > q.Get("departureTo"),
			!chosen && b.Arrival < today:
			continue
		}
		if search := strings.ToLower(q.Get("searchString")); search != "" {
			// Names are personal data: a token without that permission
			// cannot search by them.
			name := strings.ToLower(b.FirstName + " " + b.LastName)
			if !personal || !strings.Contains(name, search) {
				continue
			}
		}
		matches = append(matches, b)
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Arrival != matches[j].Arrival {
			return matches[i].Arrival < matches[j].Arrival
		}
		return matches[i].ID < matches[j].ID
	})

	data := make([]map[string]any, 0, len(matches))
	for _, b := range matches {
		_, propertyID := acct.room(b.RoomID)
		item := map[string]any{
			"id": b.ID, "propertyId": propertyID, "roomId": b.RoomID, "unitId": 1,
			"status": b.Status, "arrival": b.Arrival, "departure": b.Departure,
			"numAdult": b.Adults, "numChild": b.Children, "arrivalTime": b.ArrivalTime,
			"notes": b.Notes, "comments": b.Comments,
			"channel": b.Channel, "apiSource": b.APISource,
			"bookingTime": "2026-12-01T09:00:00Z", "modifiedTime": "2026-12-01T09:00:00Z",
			// The real API sends many more fields. One of them is included
			// to check that the connector does not pass on what it does not
			// need.
			"email": "guest@example.invalid",
		}
		if personal {
			item["firstName"], item["lastName"] = b.FirstName, b.LastName
		}
		// Without the financial permission the field is absent, not zero.
		if financial {
			item["price"] = b.Price
		}
		data = append(data, item)
	}
	return f.respond(req, http.StatusOK, f.page(req, "booking", data))
}

func (f *Fake) availability(req *http.Request, acct *account, _ credential) *http.Response {
	return f.perNight(req, acct, "availability", func(r Room, night string) any {
		// Available means: open for sale, and at least one unit unbooked.
		return acct.forSale(r, night) > acct.booked(r.ID, night)
	})
}

// unitBookings answers the endpoint Beds24 marks as beta: how many bookings
// each unit of a room has per night.
func (f *Fake) unitBookings(req *http.Request, acct *account, _ credential) *http.Response {
	// A quirk of the live endpoint: a period of one night is refused, with
	// a message that does not quite describe the problem.
	if q := req.URL.Query(); q.Get("endDate") <= q.Get("startDate") {
		return f.respond(req, http.StatusBadRequest, errorBody(400, "Parameter endDate cannot be earlier than startDate"))
	}
	return f.perNight(req, acct, "unitBookings", func(r Room, night string) any {
		// The fake does not track which unit a booking is in, so it fills
		// the units in order. Only the total matters to the connector.
		booked := acct.booked(r.ID, night)
		perUnit := map[string]int{"unassigned": 0}
		for unit := 1; unit <= units(r); unit++ {
			perUnit[strconv.Itoa(unit)] = 0
			if unit <= booked {
				perUnit[strconv.Itoa(unit)] = 1
			}
		}
		if extra := booked - units(r); extra > 0 { // overbooked
			perUnit["unassigned"] = extra
		}
		return perUnit
	})
}

// perNight builds the answer the two per-night endpoints share: one entry
// per room, holding one value per night. As on the live API, nights before
// today are left out without a word, and endDate is the last night included.
func (f *Fake) perNight(req *http.Request, acct *account, kind string, value func(Room, string) any) *http.Response {
	q := req.URL.Query()
	start, err1 := time.Parse("2006-01-02", q.Get("startDate"))
	end, err2 := time.Parse("2006-01-02", q.Get("endDate"))
	if err1 != nil || err2 != nil || end.Before(start) {
		return f.respond(req, http.StatusBadRequest, errorBody(400, "Invalid date range"))
	}
	today := f.now().UTC().Format("2006-01-02")

	data := []map[string]any{}
	for _, p := range acct.properties {
		if len(q["propertyId"]) > 0 && !slices.Contains(q["propertyId"], strconv.FormatInt(p.ID, 10)) {
			continue
		}
		for _, r := range p.Rooms {
			if len(q["roomId"]) > 0 && !slices.Contains(q["roomId"], strconv.FormatInt(r.ID, 10)) {
				continue
			}
			nights := map[string]any{}
			for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
				if night := day.Format("2006-01-02"); night >= today {
					nights[night] = value(r, night)
				}
			}
			item := map[string]any{"roomId": r.ID, "propertyId": p.ID, "name": r.Name, kind: nights}
			if kind == "unitBookings" {
				item["qty"] = strconv.Itoa(units(r)) // text on the live API, not a number
			}
			data = append(data, item)
		}
	}
	return f.respond(req, http.StatusOK, f.page(req, kind, data))
}

func (f *Fake) postBookings(req *http.Request, acct *account, _ credential) *http.Response {
	var items []map[string]any
	if err := json.NewDecoder(req.Body).Decode(&items); err != nil {
		return f.respond(req, http.StatusBadRequest, errorBody(400, "Body must be a JSON array"))
	}
	results := make([]map[string]any, 0, len(items))
	for _, item := range items {
		results = append(results, f.postBooking(acct, item))
	}
	return f.respond(req, http.StatusCreated, results)
}

func (f *Fake) postBooking(acct *account, item map[string]any) map[string]any {
	fail := func(field, message string) map[string]any {
		return map[string]any{"success": false, "errors": []map[string]any{{"action": "error", "field": field, "message": message}}}
	}
	text := func(name string) (string, bool) {
		value, ok := item[name].(string)
		return value, ok
	}

	// With an id: change an existing booking of THIS account.
	if rawID, ok := item["id"].(float64); ok {
		b, found := acct.bookings[int64(rawID)]
		if !found {
			return fail("id", "booking not found")
		}
		if value, ok := text("arrival"); ok {
			b.Arrival = value
		}
		if value, ok := text("departure"); ok {
			b.Departure = value
		}
		if value, ok := text("notes"); ok {
			b.Notes = value
		}
		f.writes++
		return map[string]any{"success": true, "modified": map[string]any{"id": b.ID}}
	}

	// Without an id the real API creates a booking. The connector never
	// asks for that, so the stand-in treats it as a mistake to be noticed,
	// unless a test of the demo-data program has allowed it.
	if !f.AllowSetup {
		return fail("id", "the stand-in does not create bookings; the connector must not ask it to")
	}
	number := func(name string) int {
		value, _ := item[name].(float64)
		return int(value)
	}
	roomID, _ := item["roomId"].(float64)
	if room, _ := acct.room(int64(roomID)); room.ID == 0 {
		return fail("roomId", "room not found")
	}
	arrival, _ := text("arrival")
	departure, _ := text("departure")
	if _, err := time.Parse("2006-01-02", arrival); err != nil {
		return fail("arrival", "must be a date")
	}
	if _, err := time.Parse("2006-01-02", departure); err != nil || departure <= arrival {
		return fail("departure", "must be a date after arrival")
	}
	created := &Booking{RoomID: int64(roomID), Arrival: arrival, Departure: departure, Adults: number("numAdult"), Children: number("numChild")}
	created.Status, _ = text("status")
	if created.Status == "" {
		created.Status = "confirmed"
	}
	created.FirstName, _ = text("firstName")
	created.LastName, _ = text("lastName")
	created.ArrivalTime, _ = text("arrivalTime")
	created.Comments, _ = text("comments")
	created.Notes, _ = text("notes")
	created.Price, _ = item["price"].(float64)
	f.nextID++
	created.ID = f.nextID
	acct.bookings[created.ID] = created
	f.writes++
	return map[string]any{"success": true, "new": map[string]any{"id": created.ID}}
}

// postProperties answers POST /properties: an item without an id creates a
// property, an item with one changes it. "roomTypes" inside an item works
// the same way for the property's room types. The connector never sends
// this; see AllowSetup.
func (f *Fake) postProperties(req *http.Request, acct *account, _ credential) *http.Response {
	var items []map[string]any
	if err := json.NewDecoder(req.Body).Decode(&items); err != nil {
		return f.respond(req, http.StatusBadRequest, errorBody(400, "Body must be a JSON array"))
	}
	fail := func(field, message string) map[string]any {
		return map[string]any{"success": false, "errors": []map[string]any{{"action": "error", "field": field, "message": message}}}
	}
	results := make([]map[string]any, 0, len(items))
	for _, item := range items {
		var property *Property
		result := map[string]any{"success": true}
		if rawID, ok := item["id"].(float64); ok {
			for i := range acct.properties {
				if acct.properties[i].ID == int64(rawID) {
					property = &acct.properties[i]
				}
			}
			if property == nil {
				results = append(results, fail("id", "property not found"))
				continue
			}
			result["modified"] = map[string]any{"id": property.ID}
		} else {
			name, _ := item["name"].(string)
			if strings.TrimSpace(name) == "" {
				results = append(results, fail("name", "a new property needs a name"))
				continue
			}
			f.nextID++
			acct.properties = append(acct.properties, Property{ID: f.nextID})
			property = &acct.properties[len(acct.properties)-1]
			result["new"] = map[string]any{"id": property.ID}
		}
		set := func(name string, target *string) {
			if value, ok := item[name].(string); ok {
				*target = value
			}
		}
		set("name", &property.Name)
		set("propertyType", &property.Type)
		set("city", &property.City)
		set("country", &property.Country)
		set("currency", &property.Currency)

		rooms, _ := item["roomTypes"].([]any)
		for _, entry := range rooms {
			fields, _ := entry.(map[string]any)
			var room *Room
			if rawID, ok := fields["id"].(float64); ok {
				for i := range property.Rooms {
					if property.Rooms[i].ID == int64(rawID) {
						room = &property.Rooms[i]
					}
				}
				if room == nil {
					result = fail("roomTypes", "room not found")
					break
				}
			} else {
				f.nextID++
				property.Rooms = append(property.Rooms, Room{ID: f.nextID, Units: 1})
				room = &property.Rooms[len(property.Rooms)-1]
			}
			if value, ok := fields["name"].(string); ok {
				room.Name = value
			}
			if value, ok := fields["roomType"].(string); ok {
				room.Type = value
			}
			if value, ok := fields["qty"].(float64); ok {
				room.Units = int(value)
			}
			if value, ok := fields["maxPeople"].(float64); ok {
				room.MaxGuests = int(value)
			}
		}
		f.writes++
		results = append(results, result)
	}
	return f.respond(req, http.StatusCreated, results)
}

// postCalendar answers POST /inventory/rooms/calendar: for each room, a
// list of periods (both ends included) with the number of units to offer for
// sale on each of their nights. The connector never sends this; see
// AllowSetup.
//
// Assumption: "numAvail" is taken as the number of units offered, before
// bookings are counted. The API description does not say whether Beds24
// counts bookings into the number or not. The demo-data program opens the
// calendar before it creates any booking, so that both readings come to the
// same thing.
func (f *Fake) postCalendar(req *http.Request, acct *account, _ credential) *http.Response {
	var items []struct {
		RoomID   int64 `json:"roomId"`
		Calendar []struct {
			From     string `json:"from"`
			To       string `json:"to"`
			NumAvail *int   `json:"numAvail"`
		} `json:"calendar"`
	}
	if err := json.NewDecoder(req.Body).Decode(&items); err != nil {
		return f.respond(req, http.StatusBadRequest, errorBody(400, "Body must be a JSON array"))
	}
	results := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if room, _ := acct.room(item.RoomID); room.ID == 0 {
			results = append(results, map[string]any{"success": false, "errors": []map[string]any{{"action": "error", "field": "roomId", "message": "room not found"}}})
			continue
		}
		for _, period := range item.Calendar {
			from, err1 := time.Parse("2006-01-02", period.From)
			to, err2 := time.Parse("2006-01-02", period.To)
			if err1 != nil || err2 != nil || to.Before(from) || period.NumAvail == nil {
				continue
			}
			for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
				night := day.Format("2006-01-02")
				if acct.opened != nil {
					if acct.opened[item.RoomID] == nil {
						acct.opened[item.RoomID] = map[string]int{}
					}
					acct.opened[item.RoomID][night] = *period.NumAvail
				}
				if *period.NumAvail > 0 {
					delete(acct.closed[item.RoomID], night)
				}
			}
		}
		f.writes++
		results = append(results, map[string]any{"success": true, "modified": map[string]any{"roomId": item.RoomID}})
	}
	return f.respond(req, http.StatusCreated, results)
}

// --- helpers ----------------------------------------------------------------

// room finds a room of the account and the id of its property.
func (a *account) room(id int64) (Room, int64) {
	for _, p := range a.properties {
		for _, r := range p.Rooms {
			if r.ID == id {
				return r, p.ID
			}
		}
	}
	return Room{}, 0
}

// forSale returns how many units of a room are offered on one night: none
// when the night is closed, or when the account is new and the calendar has
// not opened it; otherwise every unit, or the number the calendar was given.
func (a *account) forSale(r Room, night string) int {
	if a.closed[r.ID][night] {
		return 0
	}
	if a.unopened {
		return a.opened[r.ID][night]
	}
	return units(r)
}

// booked counts the bookings that occupy a room on one night. The night of
// departure is not occupied: that guest has left by then.
func (a *account) booked(roomID int64, night string) int {
	count := 0
	for _, b := range a.bookings {
		if b.RoomID == roomID && b.Status != "cancelled" && b.Arrival <= night && night < b.Departure {
			count++
		}
	}
	return count
}

func units(r Room) int {
	if r.Units <= 0 {
		return 1
	}
	return r.Units
}

// page wraps a list in the envelope Beds24 uses, cut to one page.
func (f *Fake) page(req *http.Request, kind string, all []map[string]any) map[string]any {
	number, _ := strconv.Atoi(req.URL.Query().Get("page"))
	if number < 1 {
		number = 1
	}
	start := min((number-1)*f.PageSize, len(all))
	end := min(start+f.PageSize, len(all))
	return map[string]any{
		"success": true, "type": kind, "count": end - start,
		"pages": map[string]any{"nextPageExists": end < len(all), "nextPageLink": nil},
		"data":  all[start:end],
	}
}

func errorBody(code int, message string) map[string]any {
	return map[string]any{"success": false, "type": "error", "code": code, "error": message}
}

// respond builds an HTTP response with the credit headers Beds24 sends.
func (f *Fake) respond(req *http.Request, status int, body any) *http.Response {
	encoded, err := json.Marshal(body)
	if err != nil {
		panic(err) // a bug in the fake itself
	}
	f.remaining--
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("X-FiveMinCreditLimit", "100")
	header.Set("X-FiveMinCreditLimit-Remaining", strconv.FormatFloat(f.remaining, 'f', -1, 64))
	header.Set("X-FiveMinCreditLimit-ResetsIn", "120")
	header.Set("X-Request-Cost", "1") // the live API's spelling
	return &http.Response{
		StatusCode: status,
		Status:     strconv.Itoa(status) + " " + http.StatusText(status),
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(encoded)),
		Request:    req,
		Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}
}

// Response builds a bare response, for use in an Intercept function.
func Response(status int, body string, headers map[string]string) *http.Response {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	for name, value := range headers {
		header.Set(name, value)
	}
	return &http.Response{
		StatusCode: status,
		Status:     strconv.Itoa(status) + " " + http.StatusText(status),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}
}
