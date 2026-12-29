package beds24

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxPages limits how many pages of a list are fetched for one tool call.
// Each page costs credits from the account's five-minute budget, and an
// assistant that needs more than this should narrow its question instead.
const maxPages = 5

// Booking statuses as Beds24 names them.
const (
	StatusConfirmed = "confirmed"
	StatusRequest   = "request"
	StatusNew       = "new"
	StatusCancelled = "cancelled"
	StatusBlack     = "black" // a blocked period, not a real booking
	StatusInquiry   = "inquiry"
)

// AllStatuses lists every status. Beds24 leaves out cancelled bookings unless
// they are asked for by name, so looking up one booking by its id has to ask
// for all of them.
var AllStatuses = []string{StatusConfirmed, StatusRequest, StatusNew, StatusCancelled, StatusBlack, StatusInquiry}

// Properties returns the properties the token can see, each with its room
// types.
func (c *Client) Properties(ctx context.Context, token string) ([]Property, RateLimit, error) {
	var (
		all   []Property
		limit RateLimit
	)
	for pageNumber := 1; pageNumber <= maxPages; pageNumber++ {
		query := url.Values{}
		// Without this flag Beds24 lists the properties but not their rooms.
		query.Set("includeAllRooms", "true")
		if pageNumber > 1 {
			query.Set("page", strconv.Itoa(pageNumber))
		}
		var reply page[Property]
		var err error
		limit, err = c.do(ctx, call{method: http.MethodGet, path: "/properties", query: query, headers: tokenHeader(token)}, &reply)
		if err != nil {
			return nil, limit, err
		}
		all = append(all, reply.Data...)
		if !reply.Pages.NextPageExists {
			break
		}
	}
	return all, limit, nil
}

// BookingQuery selects bookings. Empty fields do not filter. All dates are
// YYYY-MM-DD in the property's own time zone.
type BookingQuery struct {
	IDs         []int64
	PropertyIDs []int64
	RoomIDs     []int64

	Arrival     string // arrives exactly on this day
	ArrivalFrom string // arrives on or after this day
	ArrivalTo   string // arrives on or before this day

	Departure     string
	DepartureFrom string
	DepartureTo   string

	// Search matches the guest's name, e-mail address, booking id or API
	// reference. Guest names only match when the token may read personal
	// data.
	Search string

	// Statuses limits the result to these statuses. When empty, Beds24
	// returns everything except cancelled bookings.
	Statuses []string
}

// Bookings returns up to max bookings that match q. more is true when
// Beds24 had further matches that were not fetched.
//
// When q has no date and no id, Beds24 returns upcoming bookings only.
func (c *Client) Bookings(ctx context.Context, token string, q BookingQuery, max int) (bookings []Booking, more bool, limit RateLimit, err error) {
	base := url.Values{}
	addIDs(base, "id", q.IDs)
	addIDs(base, "propertyId", q.PropertyIDs)
	addIDs(base, "roomId", q.RoomIDs)
	for name, value := range map[string]string{
		"arrival":       q.Arrival,
		"arrivalFrom":   q.ArrivalFrom,
		"arrivalTo":     q.ArrivalTo,
		"departure":     q.Departure,
		"departureFrom": q.DepartureFrom,
		"departureTo":   q.DepartureTo,
		"searchString":  q.Search,
	} {
		if value != "" {
			base.Set(name, value)
		}
	}
	for _, status := range q.Statuses {
		base.Add("status", status)
	}

	for pageNumber := 1; pageNumber <= maxPages; pageNumber++ {
		query := cloneValues(base)
		if pageNumber > 1 {
			query.Set("page", strconv.Itoa(pageNumber))
		}
		var reply page[Booking]
		limit, err = c.do(ctx, call{method: http.MethodGet, path: "/bookings", query: query, headers: tokenHeader(token)}, &reply)
		if err != nil {
			return nil, false, limit, err
		}
		bookings = append(bookings, reply.Data...)
		if len(bookings) >= max {
			more = len(bookings) > max || reply.Pages.NextPageExists
			return bookings[:max], more, limit, nil
		}
		if !reply.Pages.NextPageExists {
			return bookings, false, limit, nil
		}
	}
	// The page limit was reached while Beds24 still had more.
	return bookings, true, limit, nil
}

// AvailabilityQuery selects the nights to look at. FirstNight and LastNight
// are both included; LastNight is the night before the guest would leave.
type AvailabilityQuery struct {
	PropertyIDs []int64
	RoomIDs     []int64
	FirstNight  string
	LastNight   string
}

// Availability says which nights can be sold, for each room type that
// matches q. See RoomAvailability for what "available" means in Beds24.
func (c *Client) Availability(ctx context.Context, token string, q AvailabilityQuery) ([]RoomAvailability, RateLimit, error) {
	return inventoryList[RoomAvailability](ctx, c, token, "/inventory/rooms/availability", q)
}

// Occupancy says how many bookings each room type that matches q has on
// each night.
//
// Beds24 marks this endpoint (unitBookings) as beta. The connector therefore
// uses it only to explain why a night is not available (booked, or closed
// for sale), never to decide that a change is allowed.
func (c *Client) Occupancy(ctx context.Context, token string, q AvailabilityQuery) ([]RoomOccupancy, RateLimit, error) {
	// Unlike the availability endpoint, this one refuses a period of a
	// single night ("endDate cannot be earlier than startDate", seen on the
	// live API on 29 December 2026). Asking for one night more gets the
	// answer; the extra night is simply not looked at by the caller.
	if q.FirstNight == q.LastNight {
		if day, err := time.Parse("2006-01-02", q.LastNight); err == nil {
			q.LastNight = day.AddDate(0, 0, 1).Format("2006-01-02")
		}
	}
	return inventoryList[RoomOccupancy](ctx, c, token, "/inventory/rooms/unitBookings", q)
}

// inventoryList fetches one of the per-night lists under /inventory/rooms.
// They share their parameters and their paging.
func inventoryList[T any](ctx context.Context, c *Client, token, path string, q AvailabilityQuery) ([]T, RateLimit, error) {
	base := url.Values{}
	addIDs(base, "propertyId", q.PropertyIDs)
	addIDs(base, "roomId", q.RoomIDs)
	base.Set("startDate", q.FirstNight)
	// Beds24 defines endDate as "the last night to be booked", so it matches
	// LastNight directly.
	base.Set("endDate", q.LastNight)

	var (
		all   []T
		limit RateLimit
	)
	for pageNumber := 1; pageNumber <= maxPages; pageNumber++ {
		query := cloneValues(base)
		if pageNumber > 1 {
			query.Set("page", strconv.Itoa(pageNumber))
		}
		var reply page[T]
		var err error
		limit, err = c.do(ctx, call{method: http.MethodGet, path: path, query: query, headers: tokenHeader(token)}, &reply)
		if err != nil {
			return nil, limit, err
		}
		all = append(all, reply.Data...)
		if !reply.Pages.NextPageExists {
			break
		}
	}
	return all, limit, nil
}

// BookingChange lists the fields of one booking to change. A nil field is
// left as it is.
type BookingChange struct {
	ID        int64
	Arrival   *string
	Departure *string
	Notes     *string
}

// UpdateBooking changes fields of an existing booking. It is the only call
// in this client that writes, and it can only touch a booking that already
// exists: nothing here creates or deletes one.
//
// Beds24 does not check availability when an existing booking is changed and
// does not recalculate its price. The caller is responsible for both.
//
// The endpoint (POST /bookings) accepts a list and answers with one result
// per item. An item can fail while the HTTP status still says success, so
// the result is checked as well as the status.
func (c *Client) UpdateBooking(ctx context.Context, token string, change BookingChange) (RateLimit, error) {
	if change.ID <= 0 {
		// Without an id, Beds24 would read the request as "create a new
		// booking". That must be impossible to do by accident.
		return RateLimit{}, fmt.Errorf("beds24: UpdateBooking needs the id of an existing booking")
	}
	item := map[string]any{"id": change.ID}
	if change.Arrival != nil {
		item["arrival"] = *change.Arrival
	}
	if change.Departure != nil {
		item["departure"] = *change.Departure
	}
	if change.Notes != nil {
		item["notes"] = *change.Notes
	}

	var results []struct {
		Success bool `json:"success"`
		Errors  []struct {
			Field   text `json:"field"`
			Message text `json:"message"`
		} `json:"errors"`
	}
	limit, err := c.do(ctx, call{method: http.MethodPost, path: "/bookings", headers: tokenHeader(token), body: []map[string]any{item}}, &results)
	if err != nil {
		return limit, err
	}
	if len(results) == 0 {
		return limit, fmt.Errorf("beds24: POST /bookings returned no result")
	}
	if result := results[0]; !result.Success {
		var reasons []string
		for _, e := range result.Errors {
			reason := strings.TrimSpace(string(e.Message))
			if e.Field != "" {
				reason = string(e.Field) + ": " + reason
			}
			if reason != "" {
				reasons = append(reasons, reason)
			}
		}
		message := strings.Join(reasons, "; ")
		if message == "" {
			message = "Beds24 did not accept the change and gave no reason"
		}
		return limit, &APIError{Status: http.StatusUnprocessableEntity, Message: message}
	}
	return limit, nil
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for key, values := range v {
		out[key] = append([]string(nil), values...)
	}
	return out
}
