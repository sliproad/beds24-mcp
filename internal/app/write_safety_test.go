package app_test

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sliproad/beds24-mcp/internal/beds24test"
)

// TestWriteIsRefusedWithoutMatchingConfirmation is the test the demo spec
// asks for by name: "A write without a valid confirmation token is refused
// by the server; proven by a Go test that runs in CI."
//
// Every case tries to change Emma's booking in a way that must not work. Each
// one then checks the two things that matter: the tool said no, and the fake
// Beds24 recorded no write at all.
func TestWriteIsRefusedWithoutMatchingConfirmation(t *testing.T) {
	// The change every case attempts: extend Emma's stay by one night.
	extendEmma := func(h *harness, token any) map[string]any {
		arguments := map[string]any{"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15"}
		if token != nil {
			arguments["confirmation_token"] = token
		}
		return arguments
	}
	// A real preview of that same change, returning its token.
	previewExtendEmma := func(h *harness, s session) string {
		preview := h.mustCall(s, "preview_booking_dates_change", map[string]any{
			"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15",
		})
		return preview["confirmation_token"].(string)
	}

	cases := []struct {
		name string
		// attempt returns the arguments for update_booking_dates.
		attempt func(h *harness, s session) map[string]any
		// wantWords must appear in the refusal, so the assistant is told
		// what to do next and not just "no".
		wantWords string
	}{
		{
			// Stopped one layer earlier than the others: the tool's input
			// schema marks the token as required, so the call is rejected
			// before the tool's own code runs.
			name:      "no confirmation token at all",
			attempt:   func(h *harness, s session) map[string]any { return extendEmma(h, nil) },
			wantWords: "confirmation_token",
		},
		{
			// An empty text passes the schema, so this one reaches the gate.
			name:      "an empty confirmation token",
			attempt:   func(h *harness, s session) map[string]any { return extendEmma(h, "") },
			wantWords: "not a confirmation_token this connector issued",
		},
		{
			name:      "a token the model made up",
			attempt:   func(h *harness, s session) map[string]any { return extendEmma(h, "yes-the-user-agreed") },
			wantWords: "not a confirmation_token this connector issued",
		},
		{
			name: "a real token that was altered",
			attempt: func(h *harness, s session) map[string]any {
				token := previewExtendEmma(h, s)
				// Change one character in the middle of the signed part.
				altered := token[:10] + flip(token[10]) + token[11:]
				return extendEmma(h, altered)
			},
			wantWords: "not a confirmation_token this connector issued",
		},
		{
			name: "a token previewed for other dates",
			attempt: func(h *harness, s session) map[string]any {
				// Preview shortening the stay, then try to extend it.
				preview := h.mustCall(s, "preview_booking_dates_change", map[string]any{
					"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-13",
				})
				return extendEmma(h, preview["confirmation_token"])
			},
			wantWords: "issued for a different change",
		},
		{
			name: "a token previewed for another booking",
			attempt: func(h *harness, s session) map[string]any {
				preview := h.mustCall(s, "preview_booking_dates_change", map[string]any{
					"booking_id": h.olivia, "new_arrival": "2027-01-10", "new_departure": "2027-01-13",
				})
				return extendEmma(h, preview["confirmation_token"])
			},
			wantWords: "issued for a different change",
		},
		{
			name: "a token from the other write tool",
			attempt: func(h *harness, s session) map[string]any {
				preview := h.mustCall(s, "preview_booking_note", map[string]any{
					"booking_id": h.emma, "note": "Extend by one night.",
				})
				return extendEmma(h, preview["confirmation_token"])
			},
			wantWords: "issued for a different change",
		},
		{
			name: "a token that has expired",
			attempt: func(h *harness, s session) map[string]any {
				token := previewExtendEmma(h, s)
				h.clock.Advance(11 * time.Minute) // tokens last ten
				return extendEmma(h, token)
			},
			wantWords: "has expired",
		},
		{
			name: "the booking was changed by someone else after the preview",
			attempt: func(h *harness, s session) map[string]any {
				token := previewExtendEmma(h, s)
				// A member of staff moves the arrival in Beds24 meanwhile.
				h.fake.Edit(ownerA, h.emma, func(b *beds24test.Booking) { b.Arrival = "2027-01-11" })
				return map[string]any{
					"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15",
					"confirmation_token": token,
				}
			},
			wantWords: "has changed since it was previewed",
		},
		{
			name: "the room was taken after the preview",
			attempt: func(h *harness, s session) map[string]any {
				token := previewExtendEmma(h, s)
				// Another guest books the night Emma would have been given.
				h.fake.AddBooking(ownerA, beds24test.Booking{RoomID: 111, Arrival: "2027-01-14", Departure: "2027-01-15", FirstName: "Owen", LastName: "Foster"})
				return extendEmma(h, token)
			},
			wantWords: "is booked by another guest on 2027-01-14",
		},
		{
			name: "the owner closed the night for sale after the preview",
			attempt: func(h *harness, s session) map[string]any {
				token := previewExtendEmma(h, s)
				h.fake.CloseForSale(ownerA, 111, "2027-01-14", "2027-01-14")
				return extendEmma(h, token)
			},
			wantWords: "is not open for sale in the Beds24 calendar on 2027-01-14",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)

			arguments := tc.attempt(h, s)
			// What the booking looks like just before the write attempt.
			// (One case changes it on purpose, as "someone else".)
			beforeAttempt, _ := h.fake.Booking(ownerA, h.emma)
			writesBefore := h.fake.Writes()

			refusal := h.mustRefuse(s, "update_booking_dates", arguments)

			wantContains(t, refusal, tc.wantWords)
			if got := h.fake.Writes(); got != writesBefore {
				t.Errorf("Beds24 received %d write(s); a refused change must write nothing", got-writesBefore)
			}
			after, _ := h.fake.Booking(ownerA, h.emma)
			if after != beforeAttempt {
				t.Errorf("the booking changed although the tool refused:\nbefore %+v\nafter  %+v", beforeAttempt, after)
			}
		})
	}
}

// TestPreviewedChangeIsMadeExactlyOnce is the other half: with the token
// from a preview of the same change, the write happens, and happens once.
func TestPreviewedChangeIsMadeExactlyOnce(t *testing.T) {
	h := newHarness(t)
	// This invite code also allows prices to be read, so the warning can
	// name the amount.
	withPrices := h.fake.InviteCode(ownerA, append(slices.Clone(beds24test.AllScopes), beds24test.Financial)...)
	s := h.mcpSession(h.connect(withPrices).Access)

	preview := h.mustCall(s, "preview_booking_dates_change", map[string]any{
		"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15",
	})
	wantEqual(t, "can_apply", preview["can_apply"], any(true))
	wantContains(t, preview["summary"].(string), "Emma Smith")
	// The preview must tell the person what Beds24 will not do for them.
	wantContains(t, toText(preview["warnings"]), "The price stays at 480.00 USD")
	if h.fake.Writes() != 0 {
		t.Fatal("the preview wrote to Beds24")
	}

	commit := map[string]any{
		"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15",
		"confirmation_token": preview["confirmation_token"],
	}

	// Send the same commit twice at the same moment, as a retrying or
	// confused client might. Exactly one may write.
	var wg sync.WaitGroup
	results := make([]bool, 2) // true = the call reported success
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = !h.callTool(s, "update_booking_dates", commit).IsError
		}()
	}
	wg.Wait()

	if results[0] == results[1] {
		t.Errorf("of two identical commits, exactly one should succeed; got %v", results)
	}
	wantEqual(t, "writes to Beds24", h.fake.Writes(), 1)
	after, _ := h.fake.Booking(ownerA, h.emma)
	wantEqual(t, "departure", after.Departure, "2027-01-15")
	wantEqual(t, "arrival", after.Arrival, "2027-01-10")
}

// TestPreviewSaysWhenAChangeIsImpossible checks that a preview of a change
// that cannot be made explains why and hands out no token.
func TestPreviewSaysWhenAChangeIsImpossible(t *testing.T) {
	h := newHarness(t)
	s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
	impossible := func(t *testing.T, arguments map[string]any) map[string]any {
		t.Helper()
		preview := h.mustCall(s, "preview_booking_dates_change", arguments)
		wantEqual(t, "can_apply", preview["can_apply"], any(false))
		if token, present := preview["confirmation_token"]; present {
			t.Errorf("an impossible change must not get a confirmation token, got %v", token)
		}
		return preview
	}

	// Noah arrives on the 15th, so Emma cannot stay until the 17th.
	preview := impossible(t, map[string]any{"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-17"})
	wantEqual(t, "conflicts", describeConflicts(preview["conflicts"]), "2027-01-15 booked; 2027-01-16 booked")
	wantContains(t, preview["summary"].(string), "Sea view apartment is booked by another guest on 2027-01-15, 2027-01-16")

	t.Run("a night that is closed for sale is not called booked", func(t *testing.T) {
		// What a new Beds24 account looks like: nobody is booked, yet
		// nothing is available, because the calendar is not open for sale.
		// Saying "the room is taken" would send the person looking for a
		// booking that does not exist.
		h.fake.CloseForSale(ownerA, 112, "2027-01-12", "2027-01-31")
		preview := impossible(t, map[string]any{"booking_id": h.olivia, "new_arrival": "2027-01-10", "new_departure": "2027-01-14"})
		wantContains(t, preview["summary"].(string), "Garden studio is not open for sale in the Beds24 calendar on 2027-01-12, 2027-01-13")
		// One night longer is the commonest request of all, and the one
		// where Beds24's occupancy endpoint needs special handling.
		oneMore := impossible(t, map[string]any{"booking_id": h.olivia, "new_arrival": "2027-01-10", "new_departure": "2027-01-13"})
		wantContains(t, oneMore["summary"].(string), "Garden studio is not open for sale in the Beds24 calendar on 2027-01-12 ")
	})

	t.Run("when Beds24 cannot say why, the connector does not guess", func(t *testing.T) {
		// The occupancy endpoint is marked beta by Beds24. If it fails, the
		// change is still refused; only the reason is missing.
		h.fake.Intercept = func(r *http.Request) *http.Response {
			if strings.HasSuffix(r.URL.Path, "/unitBookings") {
				return beds24test.Response(http.StatusInternalServerError, `{"success":false,"error":"beta endpoint is down"}`, nil)
			}
			return nil
		}
		defer func() { h.fake.Intercept = nil }()
		preview := impossible(t, map[string]any{"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-16"})
		wantContains(t, preview["summary"].(string), "Beds24 does not show Sea view apartment as available on 2027-01-15")
	})

	t.Run("a night in the past cannot be checked, so it is refused", func(t *testing.T) {
		// Today is 9 January. Beds24 reports availability from today on.
		preview := impossible(t, map[string]any{"booking_id": h.emma, "new_arrival": "2027-01-07", "new_departure": "2027-01-14"})
		wantContains(t, preview["summary"].(string), "Beds24 gave no availability for Sea view apartment on 2027-01-07, 2027-01-08")
		// The night of the 9th itself is free and is not listed.
		wantEqual(t, "conflicts", describeConflicts(preview["conflicts"]), "2027-01-07 no_data; 2027-01-08 no_data")
	})

	// Without the permission to see prices, the price warning is still
	// there; it just cannot name the amount.
	possible := h.mustCall(s, "preview_booking_dates_change", map[string]any{
		"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15",
	})
	wantContains(t, toText(possible["warnings"]), "The price stays as it is.")

	// A booking that came from a booking site carries a warning about it.
	channel := h.mustCall(s, "preview_booking_dates_change", map[string]any{
		"booking_id": h.olivia, "new_arrival": "2027-01-10", "new_departure": "2027-01-13",
	})
	wantContains(t, toText(channel["warnings"]), "does not change the reservation at Booking.com")
}

// TestNoteIsPreviewedThenAdded covers the second write tool, including the
// case its design exists for: a note added by staff between the preview and
// the commit must not be overwritten.
func TestNoteIsPreviewedThenAdded(t *testing.T) {
	h := newHarness(t)
	s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
	h.fake.Edit(ownerA, h.emma, func(b *beds24test.Booking) { b.Notes = "Returning guest." })

	note := map[string]any{"booking_id": h.emma, "note": "  Asked for a baby cot.\r\n"}
	preview := h.mustCall(s, "preview_booking_note", note)
	// The note is cleaned up, and the preview shows the result exactly.
	wantEqual(t, "note", preview["note"], any("Asked for a baby cot."))
	wantEqual(t, "notes_after", preview["notes_after"], any("Returning guest.\nAsked for a baby cot."))
	wantEqual(t, "writes after preview", h.fake.Writes(), 0)

	t.Run("staff edits the notes in between", func(t *testing.T) {
		h.fake.Edit(ownerA, h.emma, func(b *beds24test.Booking) { b.Notes = "Returning guest. Paid deposit in cash." })
		refusal := h.mustRefuse(s, "add_booking_note", map[string]any{
			"booking_id": h.emma, "note": "Asked for a baby cot.", "confirmation_token": preview["confirmation_token"],
		})
		wantContains(t, refusal, "has changed since it was previewed")
		got, _ := h.fake.Booking(ownerA, h.emma)
		wantEqual(t, "notes", got.Notes, "Returning guest. Paid deposit in cash.")
	})

	t.Run("a fresh preview goes through", func(t *testing.T) {
		fresh := h.mustCall(s, "preview_booking_note", note)
		added := h.mustCall(s, "add_booking_note", map[string]any{
			"booking_id": h.emma, "note": "Asked for a baby cot.", "confirmation_token": fresh["confirmation_token"],
		})
		wantEqual(t, "added", added["added"], any(true))
		got, _ := h.fake.Booking(ownerA, h.emma)
		wantEqual(t, "notes", got.Notes, "Returning guest. Paid deposit in cash.\nAsked for a baby cot.")
		wantEqual(t, "writes", h.fake.Writes(), 1)

		// The same token again: nothing more is written.
		again := h.mustRefuse(s, "add_booking_note", map[string]any{
			"booking_id": h.emma, "note": "Asked for a baby cot.", "confirmation_token": fresh["confirmation_token"],
		})
		wantEqual(t, "writes after reuse", h.fake.Writes(), 1)
		// The answer says that the note is there and where to look. It must
		// not say "the booking changed, preview again": followed to the
		// letter, that advice adds the note a second time.
		wantContains(t, again, "the change it confirms has been made")
		wantContains(t, again, "Use get_booking")
		if strings.Contains(again, "has changed since it was previewed") {
			t.Errorf("a repeated call was answered as if someone else had changed the booking: %s", again)
		}
	})
}

// TestReadOnlyConnectionCannotWrite: the person decides in Beds24 what an
// invite code may do. A code without "bookings write" gives a connection
// that can look and cannot change.
func TestReadOnlyConnectionCannotWrite(t *testing.T) {
	h := newHarness(t)
	readOnly := h.fake.InviteCode(ownerA, "read:bookings", "read:bookings-personal", "read:inventory", "read:properties")
	granted := h.connect(readOnly)
	wantEqual(t, "granted scope", granted.Scope, "bookings:read")

	s := h.mcpSession(granted.Access)
	h.mustCall(s, "get_booking", map[string]any{"booking_id": h.emma}) // reading works

	result := h.callTool(s, "preview_booking_dates_change", map[string]any{
		"booking_id": h.emma, "new_arrival": "2027-01-10", "new_departure": "2027-01-15",
	})
	if !result.IsError {
		t.Fatal("a read-only connection was allowed to preview a change")
	}
	wantContains(t, text(result), "This connection is read-only")
	// The hint ChatGPT uses to offer "connect again with more permissions".
	hint := toText(result.Meta["mcp/www_authenticate"])
	wantContains(t, hint, `error="insufficient_scope"`)
	wantContains(t, hint, issuer+"/.well-known/oauth-protected-resource/mcp")

	wantEqual(t, "writes", h.fake.Writes(), 0)
}

// flip returns a different URL-safe character, to corrupt a token.
func flip(c byte) string {
	if c == 'A' {
		return "B"
	}
	return "A"
}
