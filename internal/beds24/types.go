package beds24

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// TokenSet is what Beds24 returns when an invite code is exchanged.
type TokenSet struct {
	// Token is the access token: valid for 24 hours, sent with every call.
	Token     string `json:"token"`
	ExpiresIn int    `json:"expiresIn"` // seconds
	// RefreshToken is the long-lived credential. It stays valid as long as
	// it is used at least once every 30 days, and it does not change when it
	// is used.
	RefreshToken string `json:"refreshToken"`
}

// AccessToken is what Beds24 returns when a refresh token is used.
type AccessToken struct {
	Token     string `json:"token"`
	ExpiresIn int    `json:"expiresIn"` // seconds
}

// TokenDetails describes an access token: whose it is and what it may do.
type TokenDetails struct {
	Valid   bool
	OwnerID int64
	// Scopes are Beds24's own permission names, for example "read:bookings"
	// or "write:bookings". The person chooses them when creating the invite
	// code, and they cannot be changed afterwards.
	Scopes []string
}

// Property is a hotel, a house or another place that is let.
type Property struct {
	ID           int64
	Name         string
	Type         string // Beds24's propertyType, for example "hotel"
	City         string
	Country      string
	Currency     string
	CheckInStart string // "16:00"
	CheckInEnd   string
	CheckOutEnd  string
	Rooms        []Room
}

// Room is what Beds24 calls a room type: a kind of room that may exist in
// several identical copies ("units").
type Room struct {
	ID         int64
	PropertyID int64
	Name       string
	Type       string // Beds24's roomType, for example "double"
	Units      int    // how many identical units of this type exist
	MaxGuests  int    // 0 when Beds24 has no value
}

// Booking is one reservation. Only the fields this connector uses are kept;
// in particular it keeps no e-mail address, phone number or postal address.
type Booking struct {
	ID          int64
	PropertyID  int64
	RoomID      int64
	UnitID      int64 // 0 when the booking is not assigned to a unit
	Status      string
	SubStatus   string
	Arrival     string // YYYY-MM-DD
	Departure   string // YYYY-MM-DD, the day the guest leaves
	Adults      int
	Children    int
	Title       string
	FirstName   string
	LastName    string
	ArrivalTime string
	Comments    string // written by the guest
	Notes       string // written by the host
	// Price is the total price of the stay. Beds24 only sends it when the
	// token has the "bookings-financial" permission; PriceKnown says whether
	// it did. Without that, a missing price would look like a price of zero.
	Price        float64
	PriceKnown   bool
	Channel      string // where the booking came from, for example "airbnb"
	APISource    string // a readable form of the same, for example "Airbnb.com"
	Referer      string
	BookingTime  string
	ModifiedTime string
}

// GuestName returns the guest's name as one string, or "" if Beds24 gave
// none (which happens when the token may not read personal data).
func (b Booking) GuestName() string {
	return strings.TrimSpace(strings.TrimSpace(b.FirstName) + " " + strings.TrimSpace(b.LastName))
}

// RoomAvailability says, for one room type, which nights can be sold.
//
// "Available" in Beds24 means "open for sale": at least one unit is neither
// booked nor closed in the calendar. A night can therefore be unavailable
// although nobody is booked. RoomOccupancy answers the other question.
type RoomAvailability struct {
	RoomID     int64
	PropertyID int64
	Name       string
	// Free maps a date (YYYY-MM-DD, the night starting that day) to whether
	// at least one unit of the room type can be sold that night. Beds24
	// reports from today on: a date in the past has no entry at all.
	Free map[string]bool
}

// RoomOccupancy says, for one room type, how many bookings it has on each
// night.
type RoomOccupancy struct {
	RoomID     int64
	PropertyID int64
	Name       string
	Units      int // how many identical units the room type has
	// Booked maps a date to the number of bookings on that night, over all
	// units and including bookings not yet assigned to a unit. Like
	// availability, it has no entry for dates in the past.
	Booked map[string]int
}

// ---------------------------------------------------------------------------
// Decoding
//
// An API description says "integer" and "string", and real APIs do not always
// keep to it: a number may arrive as "12", a text as null. The two helper
// types below accept the loose forms, so that one unexpected value in one
// booking does not make a whole list fail. The exported types above stay
// plain int64, float64 and string.
// ---------------------------------------------------------------------------

// number accepts 12, 12.5, "12", "", true/false and null.
type number float64

func (n *number) UnmarshalJSON(data []byte) error {
	text := strings.Trim(strings.TrimSpace(string(data)), `"`)
	switch text {
	case "", "null", "false":
		*n = 0
		return nil
	case "true":
		*n = 1
		return nil
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return fmt.Errorf("beds24: expected a number, got %s", data)
	}
	*n = number(value)
	return nil
}

// text accepts "abc", 12, true and null.
type text string

func (t *text) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		*t = ""
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*t = text(s)
		return nil
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		// An object or a list where text was expected: keep nothing instead
		// of guessing.
		*t = ""
		return nil
	}
	*t = text(trimmed) // a bare number or boolean
	return nil
}

func (b *Booking) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID           number  `json:"id"`
		PropertyID   number  `json:"propertyId"`
		RoomID       number  `json:"roomId"`
		UnitID       number  `json:"unitId"`
		Status       text    `json:"status"`
		SubStatus    text    `json:"subStatus"`
		Arrival      text    `json:"arrival"`
		Departure    text    `json:"departure"`
		NumAdult     number  `json:"numAdult"`
		NumChild     number  `json:"numChild"`
		Title        text    `json:"title"`
		FirstName    text    `json:"firstName"`
		LastName     text    `json:"lastName"`
		ArrivalTime  text    `json:"arrivalTime"`
		Comments     text    `json:"comments"`
		Notes        text    `json:"notes"`
		Price        *number `json:"price"` // a pointer, to tell "absent" from 0
		Channel      text    `json:"channel"`
		APISource    text    `json:"apiSource"`
		Referer      text    `json:"referer"`
		BookingTime  text    `json:"bookingTime"`
		ModifiedTime text    `json:"modifiedTime"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*b = Booking{
		ID:           int64(raw.ID),
		PropertyID:   int64(raw.PropertyID),
		RoomID:       int64(raw.RoomID),
		UnitID:       int64(raw.UnitID),
		Status:       string(raw.Status),
		SubStatus:    string(raw.SubStatus),
		Arrival:      string(raw.Arrival),
		Departure:    string(raw.Departure),
		Adults:       int(raw.NumAdult),
		Children:     int(raw.NumChild),
		Title:        string(raw.Title),
		FirstName:    string(raw.FirstName),
		LastName:     string(raw.LastName),
		ArrivalTime:  string(raw.ArrivalTime),
		Comments:     string(raw.Comments),
		Notes:        string(raw.Notes),
		Channel:      string(raw.Channel),
		APISource:    string(raw.APISource),
		Referer:      string(raw.Referer),
		BookingTime:  string(raw.BookingTime),
		ModifiedTime: string(raw.ModifiedTime),
	}
	if raw.Price != nil {
		b.Price, b.PriceKnown = float64(*raw.Price), true
	}
	return nil
}

func (p *Property) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID           number `json:"id"`
		Name         text   `json:"name"`
		PropertyType text   `json:"propertyType"`
		City         text   `json:"city"`
		Country      text   `json:"country"`
		Currency     text   `json:"currency"`
		CheckInStart text   `json:"checkInStart"`
		CheckInEnd   text   `json:"checkInEnd"`
		CheckOutEnd  text   `json:"checkOutEnd"`
		RoomTypes    []Room `json:"roomTypes"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = Property{
		ID:           int64(raw.ID),
		Name:         string(raw.Name),
		Type:         string(raw.PropertyType),
		City:         string(raw.City),
		Country:      string(raw.Country),
		Currency:     string(raw.Currency),
		CheckInStart: string(raw.CheckInStart),
		CheckInEnd:   string(raw.CheckInEnd),
		CheckOutEnd:  string(raw.CheckOutEnd),
		Rooms:        raw.RoomTypes,
	}
	return nil
}

func (r *Room) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID         number `json:"id"`
		PropertyID number `json:"propertyId"`
		Name       text   `json:"name"`
		RoomType   text   `json:"roomType"`
		Qty        number `json:"qty"`
		MaxPeople  number `json:"maxPeople"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = Room{
		ID:         int64(raw.ID),
		PropertyID: int64(raw.PropertyID),
		Name:       string(raw.Name),
		Type:       string(raw.RoomType),
		Units:      int(raw.Qty),
		MaxGuests:  int(raw.MaxPeople),
	}
	return nil
}

func (a *RoomAvailability) UnmarshalJSON(data []byte) error {
	var raw struct {
		RoomID       number            `json:"roomId"`
		PropertyID   number            `json:"propertyId"`
		Name         text              `json:"name"`
		Availability map[string]number `json:"availability"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*a = RoomAvailability{
		RoomID:     int64(raw.RoomID),
		PropertyID: int64(raw.PropertyID),
		Name:       string(raw.Name),
		Free:       make(map[string]bool, len(raw.Availability)),
	}
	// The description says true/false. The number type also takes 1/0, in
	// case the API answers that way for some accounts.
	for day, free := range raw.Availability {
		a.Free[day] = free != 0
	}
	return nil
}

func (o *RoomOccupancy) UnmarshalJSON(data []byte) error {
	var raw struct {
		RoomID     number `json:"roomId"`
		PropertyID number `json:"propertyId"`
		Name       text   `json:"name"`
		Qty        number `json:"qty"` // the live API sends this one as text: "1"
		// date -> unit ("1", "2", … or "unassigned") -> number of bookings
		UnitBookings map[string]map[string]number `json:"unitBookings"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*o = RoomOccupancy{
		RoomID:     int64(raw.RoomID),
		PropertyID: int64(raw.PropertyID),
		Name:       string(raw.Name),
		Units:      int(raw.Qty),
		Booked:     make(map[string]int, len(raw.UnitBookings)),
	}
	for day, units := range raw.UnitBookings {
		total := 0
		for _, bookings := range units {
			total += int(bookings)
		}
		o.Booked[day] = total
	}
	return nil
}

// page is the envelope Beds24 wraps every list in.
type page[T any] struct {
	Success bool `json:"success"`
	Count   int  `json:"count"`
	Pages   struct {
		NextPageExists bool `json:"nextPageExists"`
	} `json:"pages"`
	Data  []T    `json:"data"`
	Error string `json:"error"`
}
