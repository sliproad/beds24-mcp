package accounts

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/sliproad/beds24-mcp/internal/beds24"
	"github.com/sliproad/beds24-mcp/internal/store"
)

// How long a list of properties is reused. Properties and rooms change
// rarely, and every tool that shows a booking needs their names.
const propertiesTTL = 5 * time.Minute

// An access token is replaced a little before it expires, so a request never
// starts with a token that runs out while it is on its way.
const refreshEarly = 2 * time.Minute

// Session is one connected Beds24 account, ready to use. Its methods are
// what the tools call. Each one makes sure a valid access token is at hand,
// calls Beds24, and remembers how much of the request budget is left.
//
// A Session can only ever reach the account it was created for: the token it
// sends is that account's token, and Beds24 decides from the token what is
// visible. There is no parameter by which one account's request could ask
// for another account's data.
type Session struct {
	manager   *Manager
	accountID string

	// tokenMu guards the credentials. It is held while a new access token
	// is fetched, so that ten requests arriving together cause one refresh,
	// not ten.
	tokenMu sync.Mutex
	creds   credentials

	// mu guards the fields below.
	mu           sync.Mutex
	lastUsed     time.Time
	properties   []beds24.Property
	propertiesAt time.Time
	limit        beds24.RateLimit
}

// AccountID returns the connector's own id for this account.
func (s *Session) AccountID() string { return s.accountID }

// Budget returns what Beds24 last reported about the account's request
// budget. See beds24.RateLimit.
func (s *Session) Budget() beds24.RateLimit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limit
}

// Properties returns the account's properties with their rooms. The result
// is reused for a few minutes.
func (s *Session) Properties(ctx context.Context) ([]beds24.Property, error) {
	now := s.manager.now()
	s.mu.Lock()
	if s.properties != nil && now.Sub(s.propertiesAt) < propertiesTTL {
		cached := s.properties
		s.mu.Unlock()
		return cached, nil
	}
	s.mu.Unlock()

	var properties []beds24.Property
	err := s.call(ctx, func(token string) (beds24.RateLimit, error) {
		var limit beds24.RateLimit
		var err error
		properties, limit, err = s.manager.api.Properties(ctx, token)
		return limit, err
	})
	if err != nil {
		return nil, err
	}
	if properties == nil {
		properties = []beds24.Property{} // "none" is a valid answer worth caching
	}
	s.mu.Lock()
	s.properties, s.propertiesAt = properties, now
	s.mu.Unlock()
	return properties, nil
}

// Bookings returns up to max bookings that match q; more says whether there
// were further matches.
func (s *Session) Bookings(ctx context.Context, q beds24.BookingQuery, max int) (bookings []beds24.Booking, more bool, err error) {
	err = s.call(ctx, func(token string) (beds24.RateLimit, error) {
		var limit beds24.RateLimit
		var err error
		bookings, more, limit, err = s.manager.api.Bookings(ctx, token, q, max)
		return limit, err
	})
	return bookings, more, err
}

// Booking returns one booking by its id, or ErrBookingNotFound.
func (s *Session) Booking(ctx context.Context, id int64) (beds24.Booking, error) {
	bookings, _, err := s.Bookings(ctx, beds24.BookingQuery{
		IDs: []int64{id},
		// Ask for every status, or a cancelled booking would look missing.
		Statuses: beds24.AllStatuses,
		// Beds24 lists "upcoming bookings only" unless told otherwise, which
		// leaves out guests who are in house and stays that have ended. A
		// lookup by id was found to return those anyway (checked against the
		// live API on 29 December 2026), but nothing in the API description
		// promises it, so the date is given as well.
		DepartureFrom: "2000-01-01",
	}, 1)
	if err != nil {
		return beds24.Booking{}, err
	}
	// Check the id as well as the count: if Beds24 ever ignored the id
	// filter, this must not hand back some other booking.
	if len(bookings) == 0 || bookings[0].ID != id {
		return beds24.Booking{}, ErrBookingNotFound
	}
	return bookings[0], nil
}

// Availability returns which nights are free for the rooms matching q.
func (s *Session) Availability(ctx context.Context, q beds24.AvailabilityQuery) ([]beds24.RoomAvailability, error) {
	var rooms []beds24.RoomAvailability
	err := s.call(ctx, func(token string) (beds24.RateLimit, error) {
		var limit beds24.RateLimit
		var err error
		rooms, limit, err = s.manager.api.Availability(ctx, token, q)
		return limit, err
	})
	return rooms, err
}

// Occupancy returns, for each room type that matches q, how many bookings it
// has on each night. See beds24.Client.Occupancy for how far to trust it.
func (s *Session) Occupancy(ctx context.Context, q beds24.AvailabilityQuery) ([]beds24.RoomOccupancy, error) {
	var rooms []beds24.RoomOccupancy
	err := s.call(ctx, func(token string) (beds24.RateLimit, error) {
		var limit beds24.RateLimit
		var err error
		rooms, limit, err = s.manager.api.Occupancy(ctx, token, q)
		return limit, err
	})
	return rooms, err
}

// UpdateBooking changes fields of a booking. The tools only call this after
// a confirmation token has been checked and spent.
func (s *Session) UpdateBooking(ctx context.Context, change beds24.BookingChange) error {
	return s.call(ctx, func(token string) (beds24.RateLimit, error) {
		return s.manager.api.UpdateBooking(ctx, token, change)
	})
}

// call runs one Beds24 request with a valid access token.
//
// If Beds24 rejects the token although we believed it valid (the owner may
// have deleted it, or the clocks disagree), a new access token is fetched
// and the request is tried once more. One retry is enough: if the fresh
// token is rejected too, trying again cannot help.
func (s *Session) call(ctx context.Context, request func(token string) (beds24.RateLimit, error)) error {
	token, err := s.accessToken(ctx, false)
	if err != nil {
		return err
	}
	limit, err := request(token)
	if beds24.IsUnauthorized(err) {
		token, refreshErr := s.accessToken(ctx, true)
		if refreshErr != nil {
			return refreshErr
		}
		limit, err = request(token)
	}
	s.mu.Lock()
	if limit.Known || limit.Cost > 0 {
		s.limit = limit
	}
	s.mu.Unlock()
	return err
}

// accessToken returns a Beds24 access token that is valid now. With force it
// fetches a new one even if the stored one looks fine.
func (s *Session) accessToken(ctx context.Context, force bool) (string, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()

	now := s.manager.now()
	if !force && s.creds.AccessToken != "" && now.Before(s.creds.AccessExpires.Add(-refreshEarly)) {
		return s.creds.AccessToken, nil
	}

	fresh, err := s.manager.api.RefreshAccessToken(ctx, s.creds.RefreshToken)
	if err != nil {
		if beds24.IsUnauthorized(err) {
			// The refresh token itself was refused (Beds24 answers 401
			// "Token not valid"). Nothing we hold works any more.
			return "", ErrDisconnected
		}
		// Anything else is passed on as it is. That includes 403, which
		// Beds24 sends when it has switched API access off for the account:
		// the refresh token is still good and works again once Beds24
		// allows it, so the connection must not be declared dead.
		return "", err
	}
	s.creds.AccessToken = fresh.Token
	s.creds.AccessExpires = now.Add(time.Duration(fresh.ExpiresIn) * time.Second)

	// Save the new access token (encrypted), so a restart does not have to
	// fetch another one. If saving fails the request can still go ahead:
	// the token is in memory and the next refresh will try to save again.
	if err := s.save(ctx); err != nil {
		s.manager.log.Warn("saving refreshed Beds24 token", "account_id", s.accountID, "error", err)
	}
	return s.creds.AccessToken, nil
}

// save writes the session's credentials back to the database, encrypted.
// The caller holds tokenMu.
func (s *Session) save(ctx context.Context) error {
	raw, err := json.Marshal(s.creds)
	if err != nil {
		return err
	}
	sealed, err := s.manager.keys.Seal(raw, store.CredentialsBinding(s.accountID))
	if err != nil {
		return err
	}
	return s.manager.store.UpdateCredentials(ctx, s.accountID, sealed)
}

func (s *Session) touch(now time.Time) {
	s.mu.Lock()
	s.lastUsed = now
	s.mu.Unlock()
}

func (s *Session) used() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastUsed
}
