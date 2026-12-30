package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sliproad/beds24-mcp/internal/accounts"
	"github.com/sliproad/beds24-mcp/internal/beds24"
	"github.com/sliproad/beds24-mcp/internal/confirm"
	"github.com/sliproad/beds24-mcp/internal/store"
)

// The two write tools, each with its preview.
//
// Both follow the same four steps, and the order of the steps is the safety
// property, so it is worth reading once:
//
//	PREVIEW                               COMMIT
//	1. load the booking                   1. load the booking again
//	2. work out the exact change          2. work out the exact change again
//	3. check it is possible               3. check it is still possible
//	4. sign a token for (account, tool,   4. check the token against what was
//	   booking, new values, state seen)      just worked out, mark it as
//	                                         spent, and only then write
//
// The commit never trusts the preview. It recomputes everything from its own
// arguments and from Beds24's current data, and the token is only the proof
// that this very change was previewed a moment ago. That is why the plan is
// built by one function per tool, used by both of its halves.

const (
	maxStayNights  = 365
	maxNoteLength  = 500  // one note
	maxNotesLength = 2000 // the notes field as a whole; Beds24's own limit
)

// ---------------------------------------------------------------------------
// Booking dates
// ---------------------------------------------------------------------------

var previewBookingDatesChange = definition{
	Name:  "preview_booking_dates_change",
	Title: "Preview a change of booking dates",
	Description: "Works out what moving, extending or shortening a booking would do, without changing anything. " +
		"It checks that Beds24 shows the room as available on the added nights and returns a confirmation_token. " +
		"update_booking_dates needs that token, so this is always the first of the two calls.",
	Kind: reads,
	// The preview changes nothing, but it is only useful to a connection
	// that may change bookings, so it asks for the same scope as the commit.
	Scope: accounts.ScopeWrite,
	// The view draws the preview as a card with a "Confirm change" button.
	// It also asks for a preview itself, when the person presses "Extend by
	// one night" on a stay in the chart.
	View:     true,
	FromView: true,
}

var updateBookingDates = definition{
	Name:  "update_booking_dates",
	Title: "Update booking dates",
	Description: "Changes the arrival and departure dates of one booking in Beds24. " +
		"It requires the confirmation_token from preview_booking_dates_change and the same booking_id and dates that were previewed; otherwise it refuses and changes nothing. " +
		"The price of the booking is not recalculated.",
	Kind:  changes,
	Scope: accounts.ScopeWrite,
	// Beds24 passes changed availability on to the booking sites the
	// property is listed on, so the effect is not confined to the account.
	ReachesOutside: true,
	// The "Confirm change" button in the view calls this tool.
	FromView: true,
}

type bookingDatesIn struct {
	BookingID    int64  `json:"booking_id" jsonschema:"Beds24 id of the booking"`
	NewArrival   string `json:"new_arrival" jsonschema:"the arrival date the booking should have, YYYY-MM-DD. Give the current date to keep it"`
	NewDeparture string `json:"new_departure" jsonschema:"the departure date the booking should have, YYYY-MM-DD. Give the current date to keep it"`
}

type previewBookingDatesOut struct {
	Booking           BookingOut    `json:"booking" jsonschema:"the booking as it is now"`
	NewArrival        string        `json:"new_arrival"`
	NewDeparture      string        `json:"new_departure"`
	NewNights         int           `json:"new_nights"`
	CanApply          bool          `json:"can_apply" jsonschema:"false when the change is not possible; summary says why"`
	Conflicts         []conflictOut `json:"conflicts" jsonschema:"the added nights the booking cannot be given, each with the reason. Empty when can_apply is true"`
	Warnings          []string      `json:"warnings" jsonschema:"things the person should know before agreeing"`
	Summary           string        `json:"summary" jsonschema:"the change in one sentence, to show to the person"`
	ConfirmationToken string        `json:"confirmation_token,omitempty" jsonschema:"give this to update_booking_dates, with the same booking_id and dates. Absent when can_apply is false"`
	ExpiresAt         string        `json:"expires_at,omitempty" jsonschema:"when the confirmation_token stops working"`
}

type updateBookingDatesIn struct {
	BookingID         int64  `json:"booking_id" jsonschema:"Beds24 id of the booking, as previewed"`
	NewArrival        string `json:"new_arrival" jsonschema:"the new arrival date, YYYY-MM-DD, as previewed"`
	NewDeparture      string `json:"new_departure" jsonschema:"the new departure date, YYYY-MM-DD, as previewed"`
	ConfirmationToken string `json:"confirmation_token" jsonschema:"the confirmation_token returned by preview_booking_dates_change for exactly this change"`
}

type updateBookingDatesOut struct {
	BookingID         int64    `json:"booking_id"`
	Changed           bool     `json:"changed"`
	Arrival           string   `json:"arrival" jsonschema:"the arrival date now"`
	Departure         string   `json:"departure" jsonschema:"the departure date now"`
	Nights            int      `json:"nights"`
	PreviousArrival   string   `json:"previous_arrival"`
	PreviousDeparture string   `json:"previous_departure"`
	Warnings          []string `json:"warnings"`
}

// datesPlan is a fully worked-out change of dates.
type datesPlan struct {
	booking   beds24.Booking
	summary   BookingOut
	arrival   string
	departure string
	conflicts []nightConflict
	warnings  []string
	change    confirm.Change
}

// nightConflict is one added night that the booking cannot be given, and why.
type nightConflict struct {
	night string
	state nightState
}

// conflictOut is one added night that a booking cannot be given, as the
// preview reports it.
type conflictOut struct {
	Night  string     `json:"night" jsonschema:"the night, YYYY-MM-DD"`
	Reason nightState `json:"reason" jsonschema:"booked: another guest has the room. closed: nobody is booked, but the night is not open for sale in the Beds24 calendar. unavailable: not available, and Beds24 did not say why. no_data: Beds24 gave no answer for this night; it reports from today on"`
}

// conflictsOut converts the conflicts for the result. It always returns a
// list, never null, because the result's JSON has to match its schema.
func conflictsOut(conflicts []nightConflict) []conflictOut {
	out := make([]conflictOut, 0, len(conflicts))
	for _, conflict := range conflicts {
		out = append(out, conflictOut{Night: conflict.night, Reason: conflict.state})
	}
	return out
}

// explainConflicts says in words why the added nights cannot be used. The
// reasons call for different actions (pick other dates, or open the nights
// in Beds24), so they are kept apart.
func explainConflicts(room string, conflicts []nightConflict) string {
	if room == "" {
		room = "the room"
	}
	reasons := []struct {
		state nightState
		text  string
	}{
		{nightBooked, "%s is booked by another guest on %s"},
		{nightClosed, "%s is not open for sale in the Beds24 calendar on %s (nobody is booked, but Beds24 does not show it as available)"},
		{nightUnavailable, "Beds24 does not show %s as available on %s"},
		{nightNoData, "Beds24 gave no availability for %s on %s (it reports from today on)"},
	}
	var parts []string
	for _, reason := range reasons {
		var nights []string
		for _, conflict := range conflicts {
			if conflict.state == reason.state {
				nights = append(nights, conflict.night)
			}
		}
		if len(nights) > 0 {
			parts = append(parts, fmt.Sprintf(reason.text, room, strings.Join(nights, ", ")))
		}
	}
	return strings.Join(parts, "; ")
}

// planDatesChange loads the booking, validates the new dates, checks
// availability and describes the change. Preview and commit both call it.
func (t *toolset) planDatesChange(ctx context.Context, session *accounts.Session, in bookingDatesIn) (datesPlan, error) {
	booking, err := t.findBooking(ctx, session, in.BookingID)
	if err != nil {
		return datesPlan{}, err
	}
	if !slices.Contains(guestStatuses, booking.Status) {
		return datesPlan{}, refuse("Booking %d has the status %q. Dates can only be changed on bookings that are confirmed, new or on request.", booking.ID, booking.Status)
	}

	arrival, err := parseDate("new_arrival", in.NewArrival)
	if err != nil {
		return datesPlan{}, err
	}
	departure, err := parseDate("new_departure", in.NewDeparture)
	if err != nil {
		return datesPlan{}, err
	}
	if !departure.After(arrival) {
		return datesPlan{}, refuse("new_departure (%s) must be after new_arrival (%s).", in.NewDeparture, in.NewArrival)
	}
	plan := datesPlan{
		booking:   booking,
		arrival:   arrival.Format(dateLayout),
		departure: departure.Format(dateLayout),
	}
	if n := nightsBetween(plan.arrival, plan.departure); n > maxStayNights {
		return datesPlan{}, refuse("That would be a stay of %d nights. The connector changes stays of up to %d nights.", n, maxStayNights)
	}
	if plan.arrival == booking.Arrival && plan.departure == booking.Departure {
		return datesPlan{}, refuse("Booking %d already runs from %s to %s. There is nothing to change.", booking.ID, booking.Arrival, booking.Departure)
	}

	names, err := directoryFor(ctx, session)
	if err != nil {
		return datesPlan{}, err
	}
	plan.conflicts, err = t.conflictingNights(ctx, session, booking, names.rooms[booking.RoomID].Units, arrival, departure)
	if err != nil {
		return datesPlan{}, err
	}
	plan.summary = names.summary(booking)
	plan.warnings = dateChangeWarnings(booking, names)

	plan.change = confirm.Change{
		Tool:      updateBookingDates.Name,
		AccountID: session.AccountID(),
		Target:    fmt.Sprintf("booking:%d", booking.ID),
		Values:    map[string]string{"arrival": plan.arrival, "departure": plan.departure},
		// What the preview saw. If any of this is different at commit
		// time, the person approved a change to a booking that has since
		// become a different booking.
		Before: fmt.Sprintf("arrival=%s departure=%s status=%s room=%d unit=%d",
			booking.Arrival, booking.Departure, booking.Status, booking.RoomID, booking.UnitID),
	}
	return plan, nil
}

func (t *toolset) previewBookingDatesChange(ctx context.Context, session *accounts.Session, in bookingDatesIn) (previewBookingDatesOut, error) {
	plan, err := t.planDatesChange(ctx, session, in)
	if err != nil {
		return previewBookingDatesOut{}, err
	}
	out := previewBookingDatesOut{
		Booking:      plan.summary,
		NewArrival:   plan.arrival,
		NewDeparture: plan.departure,
		NewNights:    nightsBetween(plan.arrival, plan.departure),
		CanApply:     len(plan.conflicts) == 0,
		Conflicts:    conflictsOut(plan.conflicts),
		Warnings:     plan.warnings,
	}
	who := describeBooking(plan.summary)
	if !out.CanApply {
		// No token is issued for a change that cannot be made.
		out.Summary = fmt.Sprintf("%s cannot be moved to %s – %s: %s.",
			upperFirst(who), plan.arrival, plan.departure, explainConflicts(plan.summary.Room, plan.conflicts))
		return out, nil
	}

	token, expires, err := t.Confirm.Issue(plan.change)
	if err != nil {
		return previewBookingDatesOut{}, err
	}
	out.ConfirmationToken = token
	out.ExpiresAt = expires.Format(time.RFC3339)
	out.Summary = fmt.Sprintf("Change %s from %s – %s (%d nights) to %s – %s (%d nights).",
		who, plan.booking.Arrival, plan.booking.Departure, plan.summary.Nights,
		plan.arrival, plan.departure, out.NewNights)
	return out, nil
}

func (t *toolset) updateBookingDates(ctx context.Context, session *accounts.Session, in updateBookingDatesIn) (updateBookingDatesOut, error) {
	plan, err := t.planDatesChange(ctx, session, bookingDatesIn{
		BookingID: in.BookingID, NewArrival: in.NewArrival, NewDeparture: in.NewDeparture,
	})
	if err != nil {
		return updateBookingDatesOut{}, err
	}
	if len(plan.conflicts) > 0 {
		return updateBookingDatesOut{}, refuse("Booking %d cannot be moved to these dates: %s. Nothing was changed.",
			plan.booking.ID, explainConflicts(plan.summary.Room, plan.conflicts))
	}

	// The gate. Until this returns nil, nothing has been written.
	if err := t.spendConfirmation(ctx, in.ConfirmationToken, plan.change, previewBookingDatesChange.Name, plan.booking.ID); err != nil {
		return updateBookingDatesOut{}, err
	}

	if err := session.UpdateBooking(ctx, beds24.BookingChange{
		ID:        plan.booking.ID,
		Arrival:   &plan.arrival,
		Departure: &plan.departure,
	}); err != nil {
		return updateBookingDatesOut{}, err
	}
	return updateBookingDatesOut{
		BookingID:         plan.booking.ID,
		Changed:           true,
		Arrival:           plan.arrival,
		Departure:         plan.departure,
		Nights:            nightsBetween(plan.arrival, plan.departure),
		PreviousArrival:   plan.booking.Arrival,
		PreviousDeparture: plan.booking.Departure,
		Warnings:          plan.warnings,
	}, nil
}

// conflictingNights returns the added nights of the new stay that the
// booking cannot be given. An empty list means the change fits.
//
// Beds24 does not check availability when an existing booking is changed, so
// the connector has to. Only the nights that are new need checking: the
// nights the booking already occupies show as not available, because of this
// very booking.
//
// The rule is deliberately the strict one: an added night is accepted only
// when Beds24 itself shows the room as available. A night that is merely
// closed for sale is refused too, with its own explanation, because the
// connector cannot know why it was closed. units is how many units the room
// type has, as far as the property list says.
func (t *toolset) conflictingNights(ctx context.Context, session *accounts.Session, booking beds24.Booking, units int, arrival, departure time.Time) ([]nightConflict, error) {
	current := map[string]bool{}
	currentArrival, err1 := time.Parse(dateLayout, booking.Arrival)
	currentDeparture, err2 := time.Parse(dateLayout, booking.Departure)
	if err1 == nil && err2 == nil {
		for _, night := range nights(currentArrival, currentDeparture) {
			current[night] = true
		}
	}

	var added []string
	for _, night := range nights(arrival, departure) {
		if !current[night] {
			added = append(added, night)
		}
	}
	conflicts := []nightConflict{}
	if len(added) == 0 {
		return conflicts, nil // the stay only gets shorter
	}

	query := beds24.AvailabilityQuery{
		RoomIDs:    []int64{booking.RoomID},
		FirstNight: added[0],
		LastNight:  added[len(added)-1],
	}
	rooms, err := session.Availability(ctx, query)
	if err != nil {
		return nil, err
	}
	var availability *beds24.RoomAvailability
	for i := range rooms {
		if rooms[i].RoomID == booking.RoomID {
			availability = &rooms[i]
		}
	}
	if availability == nil {
		// No answer is not a yes. Without knowing the room is free, the
		// connector will not offer to move a guest into it.
		return nil, refuse("Beds24 returned no availability for the room of booking %d, so the change cannot be checked. Nothing was changed.", booking.ID)
	}

	var blocked []string
	for _, night := range added {
		if free, known := availability.Free[night]; !known || !free {
			blocked = append(blocked, night)
		}
	}
	if len(blocked) == 0 {
		return conflicts, nil
	}
	// Something is in the way. Find out what, so the person is told
	// "booked by someone else" or "closed for sale" and not just "no". This
	// second answer only ever explains a refusal; it cannot turn one into a
	// yes.
	occupancy := t.occupancyByRoom(ctx, session, query)[booking.RoomID]
	for _, night := range blocked {
		conflicts = append(conflicts, nightConflict{night: night, state: stateOf(night, *availability, occupancy, units)})
	}
	return conflicts, nil
}

// dateChangeWarnings lists what a person should know before agreeing to a
// change of dates. These are facts about how Beds24 behaves that the model
// could not know and the person might not think of.
func dateChangeWarnings(booking beds24.Booking, names directory) []string {
	warnings := []string{}
	// Always said, because it is the surprise in this change: more or fewer
	// nights at the old price. The amount is added when Beds24 lets this
	// connection see prices.
	if booking.PriceKnown && booking.Price > 0 {
		price := fmt.Sprintf("%.2f", booking.Price)
		if currency := names.properties[booking.PropertyID].Currency; currency != "" {
			price += " " + currency
		}
		warnings = append(warnings, "The price stays at "+price+". Beds24 does not recalculate it when dates are changed this way.")
	} else {
		warnings = append(warnings, "The price stays as it is. Beds24 does not recalculate it when dates are changed this way, so check it in Beds24 afterwards.")
	}
	if cameFromChannel(booking) {
		from := source(booking)
		warnings = append(warnings, "This booking came from "+from+". Changing it here does not change the reservation at "+from+".")
	}
	if room, ok := names.rooms[booking.RoomID]; ok && room.Units > 1 {
		warnings = append(warnings, fmt.Sprintf("%s has %d units. Availability was checked for the room type as a whole, not for the unit this guest is in.", room.Name, room.Units))
	}
	return warnings
}

// ---------------------------------------------------------------------------
// Booking notes
// ---------------------------------------------------------------------------

var previewBookingNote = definition{
	Name:  "preview_booking_note",
	Title: "Preview a note on a booking",
	Description: "Shows how a booking's staff notes would read after adding a note, without changing anything, and returns a confirmation_token. " +
		"add_booking_note needs that token, so this is always the first of the two calls.",
	Kind:  reads,
	Scope: accounts.ScopeWrite,
	View:  true,
}

var addBookingNote = definition{
	Name:  "add_booking_note",
	Title: "Add a note to a booking",
	Description: "Adds a note to the staff notes of one booking in Beds24. Existing notes are kept; the new note goes on a new line. " +
		"It requires the confirmation_token from preview_booking_note and the same booking_id and note that were previewed; otherwise it refuses and changes nothing. " +
		"Guests do not see staff notes.",
	Kind:     addsWithoutChanging,
	Scope:    accounts.ScopeWrite,
	FromView: true,
}

type bookingNoteIn struct {
	BookingID int64  `json:"booking_id" jsonschema:"Beds24 id of the booking"`
	Note      string `json:"note" jsonschema:"the text to add to the booking's staff notes, at most 500 characters"`
}

type previewBookingNoteOut struct {
	Booking           BookingOut `json:"booking" jsonschema:"the booking as it is now"`
	Note              string     `json:"note" jsonschema:"the note exactly as it will be added"`
	NotesAfter        string     `json:"notes_after" jsonschema:"the staff notes as they will read afterwards"`
	Summary           string     `json:"summary" jsonschema:"the change in one sentence, to show to the person"`
	ConfirmationToken string     `json:"confirmation_token" jsonschema:"give this to add_booking_note, with the same booking_id and note"`
	ExpiresAt         string     `json:"expires_at" jsonschema:"when the confirmation_token stops working"`
}

type addBookingNoteIn struct {
	BookingID         int64  `json:"booking_id" jsonschema:"Beds24 id of the booking, as previewed"`
	Note              string `json:"note" jsonschema:"the note, exactly as previewed"`
	ConfirmationToken string `json:"confirmation_token" jsonschema:"the confirmation_token returned by preview_booking_note for exactly this note"`
}

type addBookingNoteOut struct {
	BookingID  int64  `json:"booking_id"`
	Added      bool   `json:"added"`
	NotesAfter string `json:"notes_after" jsonschema:"the staff notes as they read now"`
}

// notePlan is a fully worked-out note.
type notePlan struct {
	booking    beds24.Booking
	summary    BookingOut
	note       string
	notesAfter string
	change     confirm.Change
}

// planNote loads the booking, cleans the note and works out the notes field
// as it will be. Preview and commit both call it.
func (t *toolset) planNote(ctx context.Context, session *accounts.Session, in bookingNoteIn) (notePlan, error) {
	booking, err := t.findBooking(ctx, session, in.BookingID)
	if err != nil {
		return notePlan{}, err
	}

	note := cleanNote(in.Note)
	if note == "" {
		return notePlan{}, refuse("note is empty. Give the text to add.")
	}
	if n := utf8.RuneCountInString(note); n > maxNoteLength {
		return notePlan{}, refuse("The note has %d characters. A note can have at most %d.", n, maxNoteLength)
	}

	// Beds24 has one notes field per booking, not a list of notes. "Adding"
	// therefore means writing the old text plus the new line back. The old
	// text is part of the confirmation (see Before below), so a note someone
	// else added in the meantime cannot be overwritten.
	notesAfter := note
	if existing := strings.TrimRight(booking.Notes, " \t\r\n"); existing != "" {
		notesAfter = existing + "\n" + note
	}
	if n := utf8.RuneCountInString(notesAfter); n > maxNotesLength {
		return notePlan{}, refuse("Booking %d already has %d characters of notes. With this note it would have %d, and Beds24 allows %d.",
			booking.ID, utf8.RuneCountInString(booking.Notes), n, maxNotesLength)
	}

	names, err := directoryFor(ctx, session)
	if err != nil {
		return notePlan{}, err
	}
	return notePlan{
		booking:    booking,
		summary:    names.summary(booking),
		note:       note,
		notesAfter: notesAfter,
		change: confirm.Change{
			Tool:      addBookingNote.Name,
			AccountID: session.AccountID(),
			Target:    fmt.Sprintf("booking:%d", booking.ID),
			Values:    map[string]string{"note": note},
			Before:    "notes=" + booking.Notes,
		},
	}, nil
}

func (t *toolset) previewBookingNote(ctx context.Context, session *accounts.Session, in bookingNoteIn) (previewBookingNoteOut, error) {
	plan, err := t.planNote(ctx, session, in)
	if err != nil {
		return previewBookingNoteOut{}, err
	}
	token, expires, err := t.Confirm.Issue(plan.change)
	if err != nil {
		return previewBookingNoteOut{}, err
	}
	return previewBookingNoteOut{
		Booking:           plan.summary,
		Note:              plan.note,
		NotesAfter:        plan.notesAfter,
		Summary:           fmt.Sprintf("Add this note to %s: “%s”", describeBooking(plan.summary), plan.note),
		ConfirmationToken: token,
		ExpiresAt:         expires.Format(time.RFC3339),
	}, nil
}

func (t *toolset) addBookingNote(ctx context.Context, session *accounts.Session, in addBookingNoteIn) (addBookingNoteOut, error) {
	plan, err := t.planNote(ctx, session, bookingNoteIn{BookingID: in.BookingID, Note: in.Note})
	if err != nil {
		return addBookingNoteOut{}, err
	}
	// The gate. Until this returns nil, nothing has been written.
	if err := t.spendConfirmation(ctx, in.ConfirmationToken, plan.change, previewBookingNote.Name, plan.booking.ID); err != nil {
		return addBookingNoteOut{}, err
	}
	if err := session.UpdateBooking(ctx, beds24.BookingChange{ID: plan.booking.ID, Notes: &plan.notesAfter}); err != nil {
		return addBookingNoteOut{}, err
	}
	return addBookingNoteOut{BookingID: plan.booking.ID, Added: true, NotesAfter: plan.notesAfter}, nil
}

// cleanNote prepares note text for storage: no control characters (they
// have no place in a note and can hide text in some displays), Windows line
// endings turned into plain ones, no blank space at either end.
func cleanNote(note string) string {
	note = strings.ReplaceAll(note, "\r\n", "\n")
	note = strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if unicode.IsControl(r) {
			return -1 // drop
		}
		return r
	}, note)
	return strings.TrimSpace(note)
}

// ---------------------------------------------------------------------------
// Shared by both write tools
// ---------------------------------------------------------------------------

// spendConfirmation decides whether token allows change, and if so uses the
// token up. It returns nil only when the write may go ahead. Every other
// outcome is a refusal that tells the assistant how to get to a valid token.
//
// This function is the reason an assistant cannot change a booking in one
// step, whatever it has been told to do and by whom.
func (t *toolset) spendConfirmation(ctx context.Context, token string, change confirm.Change, previewTool string, bookingID int64) error {
	id, expires, err := t.Confirm.Check(token, change)
	switch {
	case errors.Is(err, confirm.ErrExpired):
		return refuseBecause(reasonExpired, "The confirmation_token has expired; a token is valid for ten minutes. Nothing was changed. Call %s again and use the new token.", previewTool)
	case errors.Is(err, confirm.ErrDifferentChange):
		return refuse("The confirmation_token was issued for a different change. Nothing was changed. A token only works with exactly the values that were previewed: call %s with the values to apply, then use the token it returns.", previewTool)
	case errors.Is(err, confirm.ErrStateChanged):
		// The booking is not as the preview saw it. Often that is this
		// token's own doing: it has already made its change, through the
		// assistant or through the button in the connector's view, and now
		// the other of the two tries as well. Saying "the booking changed,
		// preview again" would then invite the same change a second time, a
		// note added twice. So look, and say what happened.
		if used, lookupErr := t.Store.ConfirmationWasUsed(ctx, id); lookupErr == nil && used {
			return refuseBecause(reasonUsed, alreadyUsed, bookingID, previewTool)
		}
		return refuseBecause(reasonChanged, "Booking %d has changed since it was previewed, so the earlier confirmation no longer applies. Nothing was changed. Call %s again.", bookingID, previewTool)
	case err != nil:
		return refuse("That is not a confirmation_token this connector issued. Nothing was changed. Call %s first and pass on the confirmation_token it returns, unchanged.", previewTool)
	}

	// Recording the token as spent comes BEFORE the write, not after. If
	// the write then fails, the token is gone and a new preview is needed,
	// which is a small cost. The other order would allow two requests
	// arriving together to both pass the check and both write.
	err = t.Store.UseConfirmation(ctx, id, expires)
	if errors.Is(err, store.ErrAlreadyUsed) {
		return refuseBecause(reasonUsed, alreadyUsed, bookingID, previewTool)
	}
	return err
}

// alreadyUsed is the answer to a token that has made its one change. It says
// where to look, because the usual way to get here is that the person pressed
// "Confirm change" in the connector's view and the assistant then tries to
// make the same change itself (or the other way round).
const alreadyUsed = "This confirmation_token was already used, and the change it confirms has been made: by an earlier call, or by the person pressing Confirm change in the connector's view. This call changed nothing. Use get_booking to see booking %d as it is now. To make another change, call %s again."

// upperFirst returns text with its first letter as a capital, for starting
// a sentence with it.
func upperFirst(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	if size == 0 {
		return text
	}
	return string(unicode.ToUpper(first)) + text[size:]
}

// describeBooking names a booking the way a person would: guest, room,
// property, with the id for certainty.
func describeBooking(b BookingOut) string {
	who := fmt.Sprintf("booking %d", b.ID)
	if b.GuestName != "" {
		who += " (" + b.GuestName
		if b.Room != "" {
			who += ", " + b.Room
		}
		if b.Property != "" {
			who += " at " + b.Property
		}
		who += ")"
	}
	return who
}
