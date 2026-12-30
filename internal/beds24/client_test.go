package beds24_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sliproad/beds24-mcp/internal/beds24"
	"github.com/sliproad/beds24-mcp/internal/beds24test"
)

// These tests run the client against beds24test.Fake, an in-memory copy of
// the Beds24 API. TestLiveReadOnly at the end runs the same client against
// the real API, when it is given a token.

var ctx = context.Background()

const owner int64 = 1001

// setup returns a fake with one property and a client connected to it with
// a fresh access token.
func setup(t *testing.T) (*beds24test.Fake, *beds24.Client, beds24.TokenSet) {
	t.Helper()
	now := func() time.Time { return time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC) }
	fake := beds24test.New(now)
	fake.AddAccount(owner, beds24test.Property{
		ID: 11, Name: "Harbor House", Type: "apartment", City: "Portland", Country: "US", Currency: "USD",
		Rooms: []beds24test.Room{{ID: 111, Name: "Sea view apartment", Type: "apartment", Units: 1, MaxGuests: 4}},
	})
	client := beds24.New("https://api.beds24.test/v2/", fake.HTTPClient(), "beds24-mcp-test")
	tokens, err := client.ExchangeInviteCode(ctx, fake.InviteCode(owner), "test device")
	if err != nil {
		t.Fatal(err)
	}
	return fake, client, tokens
}

func TestAuthentication(t *testing.T) {
	fake, client, tokens := setup(t)
	if tokens.Token == "" || tokens.RefreshToken == "" || tokens.ExpiresIn != 86400 {
		t.Fatalf("ExchangeInviteCode = %+v", tokens)
	}

	details, err := client.TokenDetails(ctx, tokens.Token)
	if err != nil {
		t.Fatal(err)
	}
	if !details.Valid || details.OwnerID != owner || len(details.Scopes) != len(beds24test.AllScopes) {
		t.Errorf("TokenDetails = %+v", details)
	}
	// Beds24 answers 200 for a token it does not know and says so in the
	// body. That must come out as "not valid", not as an error and not as a
	// valid token with no permissions.
	unknown, err := client.TokenDetails(ctx, "not-a-token")
	if err != nil || unknown.Valid {
		t.Errorf("TokenDetails for an unknown token = %+v, %v", unknown, err)
	}

	renewed, err := client.RefreshAccessToken(ctx, tokens.RefreshToken)
	if err != nil || renewed.Token == "" || renewed.Token == tokens.Token {
		t.Errorf("RefreshAccessToken = %+v, %v", renewed, err)
	}

	// An invite code that was never issued, and a refresh token that was
	// never issued, are both "unauthorized": the caller then knows the
	// person has to connect again.
	if _, err := client.ExchangeInviteCode(ctx, "no-such-code", "test"); !beds24.IsUnauthorized(err) {
		t.Errorf("unknown invite code: %v, want an unauthorized error", err)
	}
	if _, err := client.RefreshAccessToken(ctx, "no-such-token"); !beds24.IsUnauthorized(err) {
		t.Errorf("unknown refresh token: %v, want an unauthorized error", err)
	}

	if err := client.DeleteRefreshToken(ctx, tokens.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if fake.RefreshTokens() != 0 {
		t.Error("the refresh token is still alive after DeleteRefreshToken")
	}
	if _, err := client.RefreshAccessToken(ctx, tokens.RefreshToken); !beds24.IsUnauthorized(err) {
		t.Errorf("refresh after delete: %v, want an unauthorized error", err)
	}
}

func TestProperties(t *testing.T) {
	_, client, tokens := setup(t)
	properties, limit, err := client.Properties(ctx, tokens.Token)
	if err != nil {
		t.Fatal(err)
	}
	if len(properties) != 1 {
		t.Fatalf("got %d properties, want 1", len(properties))
	}
	p := properties[0]
	if p.ID != 11 || p.Name != "Harbor House" || p.Currency != "USD" || p.CheckInStart != "16:00" || p.CheckOutEnd != "10:00" {
		t.Errorf("property = %+v", p)
	}
	// Rooms are only sent when asked for; the client must ask.
	if len(p.Rooms) != 1 || p.Rooms[0].ID != 111 || p.Rooms[0].Units != 1 || p.Rooms[0].MaxGuests != 4 || p.Rooms[0].PropertyID != 11 {
		t.Errorf("rooms = %+v", p.Rooms)
	}
	if !limit.Known || limit.Limit != 100 || limit.Cost != 1 || limit.ResetsIn != 2*time.Minute {
		t.Errorf("rate limit = %+v", limit)
	}
}

func TestBookingsFollowsPages(t *testing.T) {
	fake, client, tokens := setup(t)
	fake.PageSize = 2
	for day := 10; day < 15; day++ { // five one-night stays
		fake.AddBooking(owner, beds24test.Booking{
			RoomID: 111, Arrival: date(day), Departure: date(day + 1), FirstName: "Guest", LastName: date(day), Price: 99.5,
		})
	}

	all, more, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 || more {
		t.Errorf("got %d bookings (more=%v), want all 5 from three pages", len(all), more)
	}
	if all[0].Arrival != date(10) || all[4].Arrival != date(14) || all[0].GuestName() != "Guest "+date(10) {
		t.Errorf("first booking = %+v", all[0])
	}
	// The token has no permission to see prices, so Beds24 sends none. That
	// must come out as "not known", not as a price of zero.
	if all[0].PriceKnown || all[0].Price != 0 {
		t.Errorf("price = %v (known=%v), want unknown", all[0].Price, all[0].PriceKnown)
	}

	// Asked for three: stop early and say that there are more.
	some, more, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(some) != 3 || !more {
		t.Errorf("got %d bookings (more=%v), want 3 and more=true", len(some), more)
	}

	// Exactly as many as exist: nothing more to report.
	exact, more, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{}, 5)
	if err != nil || len(exact) != 5 || more {
		t.Errorf("got %d bookings (more=%v, err=%v), want 5 and more=false", len(exact), more, err)
	}

	// A runaway list is cut off after a fixed number of pages.
	fake.PageSize = 1
	for day := 15; day < 20; day++ {
		fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(day), Departure: date(day + 1)})
	}
	callsBefore := len(fake.Calls())
	capped, more, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if pages := len(fake.Calls()) - callsBefore; pages != 5 || len(capped) != 5 || !more {
		t.Errorf("fetched %d pages and %d bookings (more=%v), want 5 pages, 5 bookings, more=true", pages, len(capped), more)
	}
}

func TestPriceNeedsTheFinancialPermission(t *testing.T) {
	fake, client, _ := setup(t)
	fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(10), Departure: date(12), Price: 99.5})
	fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(12), Departure: date(13)}) // a free stay

	withPrices, err := client.ExchangeInviteCode(ctx, fake.InviteCode(owner, append([]string{beds24test.Financial}, beds24test.AllScopes...)...), "test")
	if err != nil {
		t.Fatal(err)
	}
	bookings, _, _, err := client.Bookings(ctx, withPrices.Token, beds24.BookingQuery{}, 10)
	if err != nil || len(bookings) != 2 {
		t.Fatalf("got %d bookings, %v", len(bookings), err)
	}
	if !bookings[0].PriceKnown || bookings[0].Price != 99.5 {
		t.Errorf("first booking: price = %v (known=%v), want 99.5", bookings[0].Price, bookings[0].PriceKnown)
	}
	// A price of zero that Beds24 did send is a known price.
	if !bookings[1].PriceKnown || bookings[1].Price != 0 {
		t.Errorf("free stay: price = %v (known=%v), want a known 0", bookings[1].Price, bookings[1].PriceKnown)
	}
}

func TestListWithoutDatesLeavesOutGuestsInTheHouse(t *testing.T) {
	// This is Beds24's behaviour, reproduced by the stand-in; the test is
	// here so that nobody "simplifies" a caller into relying on the default.
	fake, client, tokens := setup(t)
	inHouse := fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(7), Departure: date(10)})
	fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(10), Departure: date(12)})

	byDefault, _, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{}, 10)
	if err != nil || len(byDefault) != 1 || byDefault[0].Arrival != date(10) {
		t.Errorf("without dates: %d bookings, %v; want only the one that has not arrived", len(byDefault), err)
	}
	withDate, _, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{DepartureFrom: date(8)}, 10)
	if err != nil || len(withDate) != 2 {
		t.Errorf("with departureFrom: %d bookings, %v; want both", len(withDate), err)
	}
	byID, _, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{IDs: []int64{inHouse}}, 10)
	if err != nil || len(byID) != 1 {
		t.Errorf("by id: %d bookings, %v; want the guest in the house", len(byID), err)
	}
}

func TestBookingsFilters(t *testing.T) {
	fake, client, tokens := setup(t)
	emma := fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(10), Departure: date(14), FirstName: "Emma", LastName: "Smith"})
	fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(15), Departure: date(18), FirstName: "Noah", LastName: "Muñoz"})
	fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(20), Departure: date(22), FirstName: "Iva", LastName: "Kos", Status: "cancelled"})

	count := func(q beds24.BookingQuery) int {
		t.Helper()
		found, _, _, err := client.Bookings(ctx, tokens.Token, q, 50)
		if err != nil {
			t.Fatal(err)
		}
		return len(found)
	}
	for name, tc := range map[string]struct {
		query beds24.BookingQuery
		want  int
	}{
		"no filter leaves out cancelled bookings": {beds24.BookingQuery{}, 2},
		"by id":                                 {beds24.BookingQuery{IDs: []int64{emma}}, 1},
		"by guest name with a non-ASCII letter": {beds24.BookingQuery{Search: "Muñoz"}, 1},
		"arrival on a day":                      {beds24.BookingQuery{Arrival: date(15)}, 1},
		"arrival in a range":                    {beds24.BookingQuery{ArrivalFrom: date(10), ArrivalTo: date(15)}, 2},
		"departure on a day":                    {beds24.BookingQuery{Departure: date(14)}, 1},
		"cancelled only":                        {beds24.BookingQuery{Statuses: []string{beds24.StatusCancelled}}, 1},
		"every status":                          {beds24.BookingQuery{Statuses: beds24.AllStatuses}, 3},
		"a room that does not exist":            {beds24.BookingQuery{RoomIDs: []int64{999}}, 0},
	} {
		if got := count(tc.query); got != tc.want {
			t.Errorf("%s: got %d bookings, want %d", name, got, tc.want)
		}
	}
}

func TestAvailability(t *testing.T) {
	fake, client, tokens := setup(t)
	fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(10), Departure: date(12)})

	rooms, _, err := client.Availability(ctx, tokens.Token, beds24.AvailabilityQuery{
		RoomIDs: []int64{111}, FirstNight: date(9), LastNight: date(12),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rooms) != 1 || rooms[0].RoomID != 111 || rooms[0].Name != "Sea view apartment" {
		t.Fatalf("Availability = %+v", rooms)
	}
	// Taken on the nights of the 10th and 11th. The 12th is the day the
	// guest leaves, so that night is free again.
	want := map[string]bool{date(9): true, date(10): false, date(11): false, date(12): true}
	for night, free := range want {
		if got, ok := rooms[0].Free[night]; !ok || got != free {
			t.Errorf("night of %s: free=%v (present=%v), want %v", night, got, ok, free)
		}
	}
	if len(rooms[0].Free) != len(want) {
		t.Errorf("got %d nights, want %d", len(rooms[0].Free), len(want))
	}

	// Nights before today (the 9th) are not reported at all.
	past, _, err := client.Availability(ctx, tokens.Token, beds24.AvailabilityQuery{RoomIDs: []int64{111}, FirstNight: date(7), LastNight: date(9)})
	if err != nil || len(past) != 1 || len(past[0].Free) != 1 {
		t.Errorf("asking from the 7th: %+v, %v; want only the night of the 9th", past, err)
	}
}

func TestOccupancy(t *testing.T) {
	fake, client, tokens := setup(t)
	fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(10), Departure: date(12)})
	// Closed for sale, but nobody is booked: availability says no, occupancy
	// says zero. Telling these apart is what Occupancy is for.
	fake.CloseForSale(owner, 111, date(13), date(13))
	query := beds24.AvailabilityQuery{RoomIDs: []int64{111}, FirstNight: date(9), LastNight: date(13)}

	rooms, _, err := client.Occupancy(ctx, tokens.Token, query)
	if err != nil {
		t.Fatal(err)
	}
	// Units arrives as the text "1" on the live API; it must still be read.
	if len(rooms) != 1 || rooms[0].RoomID != 111 || rooms[0].Units != 1 {
		t.Fatalf("Occupancy = %+v", rooms)
	}
	for night, want := range map[string]int{date(9): 0, date(10): 1, date(11): 1, date(12): 0, date(13): 0} {
		if got, ok := rooms[0].Booked[night]; !ok || got != want {
			t.Errorf("night of %s: %d bookings (present=%v), want %d", night, got, ok, want)
		}
	}
	available, _, err := client.Availability(ctx, tokens.Token, query)
	if err != nil {
		t.Fatal(err)
	}
	if available[0].Free[date(13)] || !available[0].Free[date(12)] {
		t.Errorf("availability = %+v; want the 13th closed and the 12th free", available[0].Free)
	}

	// Beds24 refuses to report occupancy for a single night. The client has
	// to get the answer anyway, because "may this guest stay one more
	// night?" is the most common question there is.
	oneNight, _, err := client.Occupancy(ctx, tokens.Token, beds24.AvailabilityQuery{RoomIDs: []int64{111}, FirstNight: date(10), LastNight: date(10)})
	if err != nil {
		t.Fatalf("occupancy for a single night: %v", err)
	}
	if got, ok := oneNight[0].Booked[date(10)]; !ok || got != 1 {
		t.Errorf("single night of the 10th: %d bookings (present=%v), want 1", got, ok)
	}
}

func TestUpdateBooking(t *testing.T) {
	fake, client, tokens := setup(t)
	id := fake.AddBooking(owner, beds24test.Booking{RoomID: 111, Arrival: date(10), Departure: date(12), Notes: "Old note."})

	departure, notes := date(13), "Old note.\nNew note."
	if _, err := client.UpdateBooking(ctx, tokens.Token, beds24.BookingChange{ID: id, Departure: &departure, Notes: &notes}); err != nil {
		t.Fatal(err)
	}
	got, _ := fake.Booking(owner, id)
	// Only what was named changes: the arrival was left alone.
	if got.Arrival != date(10) || got.Departure != date(13) || got.Notes != notes {
		t.Errorf("after the update: %+v", got)
	}

	// Beds24 answers HTTP 201 even when the one item in the request failed.
	// That must come out as an error, or a failed write would be reported
	// to the person as done.
	_, err := client.UpdateBooking(ctx, tokens.Token, beds24.BookingChange{ID: 424242, Departure: &departure})
	var apiErr *beds24.APIError
	if !errors.As(err, &apiErr) || !strings.Contains(apiErr.Message, "booking not found") {
		t.Errorf("updating a booking that does not exist: %v, want an APIError naming the reason", err)
	}
	if fake.Writes() != 1 {
		t.Errorf("Beds24 recorded %d writes, want 1", fake.Writes())
	}
}

func TestUpdateBookingCannotCreate(t *testing.T) {
	// Beds24 uses one endpoint for "change" and "create": an item without
	// an id creates a booking. The client must never send such an item.
	fake, client, tokens := setup(t)
	departure := date(13)
	calls := len(fake.Calls())
	if _, err := client.UpdateBooking(ctx, tokens.Token, beds24.BookingChange{Departure: &departure}); err == nil {
		t.Error("an update without a booking id was sent")
	}
	if len(fake.Calls()) != calls || fake.Writes() != 0 {
		t.Error("a request reached Beds24 for an update without a booking id")
	}
}

func TestRefusalsAreToldApart(t *testing.T) {
	// 401 and 403 need opposite reactions. After a 401 a new token may
	// help, and if it does not the person has to connect again. After a 403
	// a new token changes nothing, and connecting again would throw away a
	// connection that works as soon as Beds24 allows it.
	fake, client, tokens := setup(t)
	fake.Intercept = func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, "/authentication/token") {
			// Word for word what a trial account received on 29 December 2026.
			return beds24test.Response(http.StatusForbidden, `{"success":false,"type":"error","code":403,"error":"API access becomes available once the account has been approved. Contact support to ask for approval"}`, nil)
		}
		return nil
	}
	_, err := client.RefreshAccessToken(ctx, tokens.RefreshToken)
	var apiErr *beds24.APIError
	if !beds24.IsForbidden(err) || beds24.IsUnauthorized(err) || !errors.As(err, &apiErr) || !strings.HasPrefix(apiErr.Message, "API access becomes available") {
		t.Errorf("account without API approval: %v; want a forbidden error carrying Beds24's reason", err)
	}
	fake.Intercept = nil
	if _, err := client.RefreshAccessToken(ctx, "no-such-token"); !beds24.IsUnauthorized(err) || beds24.IsForbidden(err) {
		t.Errorf("unknown refresh token: %v; want an unauthorized error", err)
	}
}

func TestErrorsAreUsefulAndSafeToLog(t *testing.T) {
	fake, client, tokens := setup(t)

	t.Run("rate limited", func(t *testing.T) {
		fake.Intercept = func(*http.Request) *http.Response {
			return beds24test.Response(http.StatusTooManyRequests, `{"success":false,"code":429,"error":"Credit limit exceeded"}`, map[string]string{"Retry-After": "45"})
		}
		_, _, err := client.Properties(ctx, tokens.Token)
		var apiErr *beds24.APIError
		if !beds24.IsRateLimited(err) || !errors.As(err, &apiErr) || apiErr.RetryAfter != 45*time.Second || apiErr.Message != "Credit limit exceeded" {
			t.Errorf("got %v (%+v)", err, apiErr)
		}
	})

	t.Run("rate limited, with only Beds24's own headers", func(t *testing.T) {
		fake.Intercept = func(*http.Request) *http.Response {
			return beds24test.Response(http.StatusTooManyRequests, `{"error":"Credit limit exceeded"}`, map[string]string{
				"X-FiveMinCreditLimit": "100", "X-FiveMinCreditLimit-Remaining": "0", "X-FiveMinCreditLimit-ResetsIn": "90",
			})
		}
		_, _, err := client.Properties(ctx, tokens.Token)
		var apiErr *beds24.APIError
		if !errors.As(err, &apiErr) || apiErr.RetryAfter != 90*time.Second {
			t.Errorf("got %v (%+v), want RetryAfter of 90 s", err, apiErr)
		}
	})

	t.Run("an error page that is not JSON", func(t *testing.T) {
		fake.Intercept = func(*http.Request) *http.Response {
			return beds24test.Response(http.StatusBadGateway, "<html><body>Bad gateway</body></html>", nil)
		}
		_, _, err := client.Properties(ctx, tokens.Token)
		var apiErr *beds24.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadGateway || apiErr.Message != "" {
			t.Errorf("got %v (%+v)", err, apiErr)
		}
	})

	t.Run("a success that is not JSON", func(t *testing.T) {
		fake.Intercept = func(*http.Request) *http.Response {
			return beds24test.Response(http.StatusOK, "<html>maintenance</html>", nil)
		}
		if _, _, err := client.Properties(ctx, tokens.Token); err == nil {
			t.Error("an HTML page was accepted as a list of properties")
		}
	})

	t.Run("a reply that never ends", func(t *testing.T) {
		fake.Intercept = func(*http.Request) *http.Response {
			return beds24test.Response(http.StatusOK, `{"data":"`+strings.Repeat("x", 9<<20)+`"}`, nil)
		}
		_, _, err := client.Properties(ctx, tokens.Token)
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Errorf("got %v, want a size error", err)
		}
	})

	t.Run("no error ever contains a token or a guest's name", func(t *testing.T) {
		// A connection failure is reported by net/http with the full URL,
		// which here holds the search text. A rejected token is reported by
		// Beds24. Neither message may carry the token or the name.
		fake.Intercept = func(*http.Request) *http.Response { return nil }
		broken := beds24.New("https://api.beds24.test/v2", &http.Client{Transport: failingTransport{}}, "test")
		_, _, _, transportErr := broken.Bookings(ctx, tokens.Token, beds24.BookingQuery{Search: "Smith"}, 10)
		_, _, _, rejectedErr := client.Bookings(ctx, "secret-token-value", beds24.BookingQuery{Search: "Smith"}, 10)
		for name, err := range map[string]error{"connection failure": transportErr, "rejected token": rejectedErr} {
			if err == nil {
				t.Errorf("%s: no error", name)
				continue
			}
			for _, secret := range []string{tokens.Token, "secret-token-value", "Smith"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%s: the error text contains %q: %v", name, secret, err)
				}
			}
		}
	})
}

func TestRequestsCarryWhatBeds24Expects(t *testing.T) {
	fake, client, tokens := setup(t)
	var seen *http.Request
	fake.Intercept = func(r *http.Request) *http.Response { seen = r; return nil }

	if _, _, _, err := client.Bookings(ctx, tokens.Token, beds24.BookingQuery{PropertyIDs: []int64{11, 12}, Search: "Emma Smith"}, 10); err != nil {
		t.Fatal(err)
	}
	if got := seen.Header.Get("token"); got != tokens.Token {
		t.Errorf("token header = %q", got)
	}
	if seen.Header.Get("User-Agent") != "beds24-mcp-test" || seen.Header.Get("Accept") != "application/json" {
		t.Errorf("headers = %v", seen.Header)
	}
	// The token goes in a header and nowhere else.
	if strings.Contains(seen.URL.String(), tokens.Token) {
		t.Error("the token is in the URL")
	}
	// A list is sent as a repeated parameter, and text is escaped.
	if got := seen.URL.RawQuery; got != "propertyId=11&propertyId=12&searchString=Emma+Smith" {
		t.Errorf("query = %q", got)
	}
	// A trailing slash on the configured address does not double up.
	if got := seen.URL.Path; got != "/v2/bookings" {
		t.Errorf("path = %q", got)
	}
}

// TestLiveReadOnly runs the client against the real Beds24 API. It only
// reads. It is skipped unless BEDS24_REFRESH_TOKEN is set:
//
//	BEDS24_REFRESH_TOKEN=... go test ./internal/beds24 -run TestLiveReadOnly -v
//
// Its purpose is to catch what a fake cannot: a header name, a field name or
// a status code that the real API handles differently from its description.
func TestLiveReadOnly(t *testing.T) {
	refreshToken := os.Getenv("BEDS24_REFRESH_TOKEN")
	if refreshToken == "" {
		t.Skip("BEDS24_REFRESH_TOKEN is not set")
	}
	client := beds24.New(beds24.DefaultBaseURL, &http.Client{Timeout: 20 * time.Second}, "sliproad-beds24-mcp/test")

	access, err := client.RefreshAccessToken(ctx, refreshToken)
	if err != nil {
		t.Fatalf("refreshing the access token: %v", err)
	}
	if access.Token == "" || access.ExpiresIn <= 0 {
		t.Fatalf("token reply has an empty token or no lifetime (expiresIn=%d)", access.ExpiresIn)
	}

	details, err := client.TokenDetails(ctx, access.Token)
	if err != nil || !details.Valid || details.OwnerID == 0 {
		t.Fatalf("token details: valid=%v owner set=%v err=%v", details.Valid, details.OwnerID != 0, err)
	}
	t.Logf("token is valid; scopes: %s", strings.Join(details.Scopes, ", "))

	properties, limit, err := client.Properties(ctx, access.Token)
	if err != nil {
		t.Fatalf("listing properties: %v", err)
	}
	t.Logf("%d properties; request cost %.2f credits; budget headers present: %v", len(properties), limit.Cost, limit.Known)
	if limit.Cost <= 0 {
		t.Error("the request cost header was not understood")
	}
	rooms := 0
	for _, p := range properties {
		if p.ID == 0 || p.Name == "" {
			t.Errorf("a property came back without an id or a name: %+v", p)
		}
		rooms += len(p.Rooms)
	}
	if len(properties) > 0 && rooms == 0 {
		t.Error("no property has rooms; includeAllRooms was not honoured")
	}

	// Upcoming bookings, then every booking of the last and next year. The
	// second query is the shape get_booking relies on to find past stays.
	upcoming, _, _, err := client.Bookings(ctx, access.Token, beds24.BookingQuery{}, 50)
	if err != nil {
		t.Fatalf("listing upcoming bookings: %v", err)
	}
	everything, more, _, err := client.Bookings(ctx, access.Token, beds24.BookingQuery{
		Statuses: beds24.AllStatuses, DepartureFrom: "2000-01-01",
	}, 50)
	if err != nil {
		t.Fatalf("listing bookings of every status and date: %v", err)
	}
	t.Logf("%d upcoming bookings; %d bookings of any date and status (more=%v)", len(upcoming), len(everything), more)
	if len(everything) < len(upcoming) {
		t.Error("asking for every date and status returned fewer bookings than the default")
	}

	// Availability for the next two weeks.
	today := time.Now().UTC()
	availability, _, err := client.Availability(ctx, access.Token, beds24.AvailabilityQuery{
		FirstNight: today.Format("2006-01-02"), LastNight: today.AddDate(0, 0, 13).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatalf("reading availability: %v", err)
	}
	t.Logf("availability for %d room types", len(availability))
	for _, room := range availability {
		if room.RoomID == 0 || len(room.Free) != 14 {
			t.Errorf("room %d: got %d nights, want 14", room.RoomID, len(room.Free))
		}
	}
	if rooms > 0 && len(availability) == 0 {
		t.Error("the account has rooms but availability came back empty")
	}

	// Occupancy, from the endpoint Beds24 marks as beta.
	occupancy, _, err := client.Occupancy(ctx, access.Token, beds24.AvailabilityQuery{
		FirstNight: today.Format("2006-01-02"), LastNight: today.AddDate(0, 0, 13).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatalf("reading occupancy: %v", err)
	}
	for _, room := range occupancy {
		free, booked := 0, 0
		for _, n := range room.Booked {
			if n > 0 {
				booked++
			}
		}
		for _, a := range availability {
			if a.RoomID == room.RoomID {
				for _, isFree := range a.Free {
					if isFree {
						free++
					}
				}
			}
		}
		t.Logf("room %d: %d unit(s); of 14 nights, %d available for sale and %d with a booking", room.RoomID, room.Units, free, booked)
		if room.RoomID == 0 || room.Units < 1 || len(room.Booked) != 14 {
			t.Errorf("room %d: units=%d, %d nights; want at least 1 unit and 14 nights", room.RoomID, room.Units, len(room.Booked))
		}
	}
	if len(occupancy) != len(availability) {
		t.Errorf("occupancy covers %d room types, availability %d", len(occupancy), len(availability))
	}

	// What this test deliberately does not do: send made-up tokens to see the
	// refusals. Repeated failed sign-ins look like an attack from the other
	// side, and they are not needed: the refusals are written down in
	// docs/beds24-api.md and reproduced by the stand-in.
}

// date returns a day in January 2027 as YYYY-MM-DD.
func date(day int) string {
	return time.Date(2027, 1, day, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

// failingTransport fails every request the way a network failure does.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}
