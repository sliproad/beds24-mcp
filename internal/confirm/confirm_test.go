package confirm

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/sliproad/beds24-mcp/internal/secret"
)

// These tests pin down the confirmation token on its own, without a server
// around it. The end-to-end proof that a write tool refuses to act without a
// valid token is in internal/app/write_safety_test.go.

func keyring(t *testing.T, fill byte) *secret.Keyring {
	t.Helper()
	keys, err := secret.NewKeyring(bytes.Repeat([]byte{fill}, secret.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// previewed is the change the tests approve: move a booking by one night.
func previewed() Change {
	return Change{
		Tool:      "update_booking_dates",
		AccountID: "acct_a",
		Target:    "booking:70000001",
		Values:    map[string]string{"arrival": "2027-01-10", "departure": "2027-01-15"},
		Before:    "arrival=2027-01-10 departure=2027-01-14",
	}
}

func TestTokenApprovesExactlyTheChangeThatWasPreviewed(t *testing.T) {
	now := time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC)
	signer := NewSigner(keyring(t, 1), 10*time.Minute, func() time.Time { return now })

	token, expires, err := signer.Issue(previewed())
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(10 * time.Minute); !expires.Equal(want) {
		t.Errorf("expires at %v, want %v", expires, want)
	}

	// The same change, described again from scratch, is approved. This is
	// what the commit tool does: it rebuilds the change from its own
	// arguments and the booking as it is now.
	id, checkedExpiry, err := signer.Check(token, previewed())
	if err != nil {
		t.Fatalf("the previewed change was refused: %v", err)
	}
	if id == "" || !checkedExpiry.Equal(expires) {
		t.Errorf("Check returned id %q and expiry %v", id, checkedExpiry)
	}

	// Change any single part of the description and the token no longer
	// fits. Each case names what an assistant, or someone steering it, might
	// try to slip past the person who approved the preview.
	for name, alter := range map[string]func(*Change){
		"another tool":          func(c *Change) { c.Tool = "add_booking_note" },
		"another account":       func(c *Change) { c.AccountID = "acct_b" },
		"another booking":       func(c *Change) { c.Target = "booking:70000002" },
		"a different new value": func(c *Change) { c.Values["departure"] = "2027-01-20" },
		"an extra value":        func(c *Change) { c.Values["price"] = "0" },
		"a value left out":      func(c *Change) { delete(c.Values, "arrival") },
		"values swapped": func(c *Change) {
			c.Values["arrival"], c.Values["departure"] = c.Values["departure"], c.Values["arrival"]
		},
		"same text, split elsewhere": func(c *Change) {
			// Without length prefixes in the hash, "arrival"+"2027…" and
			// "arriva"+"l2027…" would look the same.
			c.Values = map[string]string{"arriva": "l2027-01-10", "departure": "2027-01-15"}
		},
	} {
		changed := previewed()
		alter(&changed)
		if _, _, err := signer.Check(token, changed); !errors.Is(err, ErrDifferentChange) {
			t.Errorf("%s: Check = %v, want ErrDifferentChange", name, err)
		}
	}

	// The booking is no longer what the person saw in the preview.
	moved := previewed()
	moved.Before = "arrival=2027-01-11 departure=2027-01-14"
	gotID, _, err := signer.Check(token, moved)
	if !errors.Is(err, ErrStateChanged) {
		t.Errorf("booking changed after the preview: Check = %v, want ErrStateChanged", err)
	}
	// This refusal alone still names the token, so that the caller can find
	// out whether the token itself made the change that is in the way.
	wantID, _, err := signer.Check(token, previewed())
	if err != nil {
		t.Fatal(err)
	}
	if gotID == "" || gotID != wantID {
		t.Errorf("id returned with ErrStateChanged = %q, want the token's id %q", gotID, wantID)
	}
	// Every other refusal names nothing.
	other := previewed()
	other.Target = "booking:99999"
	if id, _, _ := signer.Check(token, other); id != "" {
		t.Errorf("a token for a different change gave away its id: %q", id)
	}
}

func TestTokenExpires(t *testing.T) {
	now := time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC)
	signer := NewSigner(keyring(t, 1), 10*time.Minute, func() time.Time { return now })
	token, _, _ := signer.Issue(previewed())

	now = now.Add(10*time.Minute - time.Second)
	if _, _, err := signer.Check(token, previewed()); err != nil {
		t.Errorf("one second before expiry: %v", err)
	}
	now = now.Add(time.Second) // exactly at the expiry time: no longer valid
	if _, _, err := signer.Check(token, previewed()); !errors.Is(err, ErrExpired) {
		t.Errorf("at expiry: Check = %v, want ErrExpired", err)
	}
	// An expired token for a different change reports "expired", so the
	// advice is always "preview again".
	other := previewed()
	other.Target = "booking:1"
	if _, _, err := signer.Check(token, other); !errors.Is(err, ErrExpired) {
		t.Errorf("expired and different: Check = %v, want ErrExpired", err)
	}
}

func TestOnlyThisServersTokensAreAccepted(t *testing.T) {
	now := func() time.Time { return time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC) }
	keys := keyring(t, 1)
	signer := NewSigner(keys, 10*time.Minute, now)
	token, _, _ := signer.Issue(previewed())

	// A token signed by a server with another key.
	foreign, _, _ := NewSigner(keyring(t, 2), 10*time.Minute, now).Issue(previewed())

	// A value signed by THIS server, with the right content, but for another
	// purpose: the kind of ticket the connect page uses. If purposes were
	// not kept apart, anything the server signs could pass as an approval.
	wrongPurpose := keys.SignTicket("authorize-request", []byte(`{"v":1,"id":"cnf_x","exp":4102444800,"chg":"","st":""}`))

	for name, candidate := range map[string]string{
		"empty":                  "",
		"plain words":            "yes, the user confirmed",
		"another server's":       foreign,
		"signed for another use": wrongPurpose,
		"cut short":              token[:len(token)-5],
	} {
		if _, _, err := signer.Check(candidate, previewed()); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Check = %v, want ErrInvalid", name, err)
		}
	}

	// Spaces or a line break around a real token are forgiven: models
	// sometimes add them when they copy a value.
	if _, _, err := signer.Check("  "+token+"\n", previewed()); err != nil {
		t.Errorf("token with surrounding whitespace: %v", err)
	}
}

func TestEachTokenHasItsOwnID(t *testing.T) {
	signer := NewSigner(keyring(t, 1), 10*time.Minute, time.Now)
	first, _, _ := signer.Issue(previewed())
	second, _, _ := signer.Issue(previewed())

	// Two previews of the same change give two tokens with different ids.
	// The id is what gets recorded as "used", so using one does not use up
	// the other.
	firstID, _, err1 := signer.Check(first, previewed())
	secondID, _, err2 := signer.Check(second, previewed())
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if firstID == secondID {
		t.Error("two tokens share an id")
	}
}
