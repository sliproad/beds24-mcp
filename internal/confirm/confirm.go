// Package confirm implements the "preview first, then commit" rule for tools
// that change data.
//
// The problem it solves: an AI model decides which tools to call. If a tool
// that changes a booking simply did what it was told, one wrong guess by the
// model (or one instruction hidden in a guest's comment) would change real
// data. So every change takes two calls:
//
//  1. A preview tool works out the exact change, shows it, and returns a
//     confirmation token.
//  2. The write tool takes the same arguments plus that token, and refuses
//     unless the token was issued for exactly this change.
//
// A confirmation token is a signed note that says: "account A previewed
// change C to target T, while T looked like S, and this is valid until E".
// The write tool rebuilds that sentence from what it was asked to do and from
// the current state of the target, and compares. Any difference means no.
//
// The token is signed, not encrypted, and it holds only hashes, so it reveals
// nothing about the booking. It can pass through the model safely: the model
// cannot make a valid one, and changing a single character breaks it.
//
// What this does not prove: that a person read the preview. Asking the person
// is done in front of this server: by the app (Claude, ChatGPT) before it lets
// the model run a write tool, or by the "Confirm change" button in the
// connector's own view (tools/view.go). This package makes sure the server
// holds its side of the bargain: a write is only possible after a preview of
// that same write.
package confirm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sliproad/beds24-mcp/internal/secret"
)

// ticketPurpose keeps confirmation tokens apart from every other signed
// value this server makes. See secret.Keyring.SignTicket.
const ticketPurpose = "confirm-write"

// The reasons a token is refused. The write tools turn each one into a
// message that says what to do next.
var (
	// ErrInvalid: not a token this server made, or it was altered.
	ErrInvalid = errors.New("confirm: not a valid confirmation token")
	// ErrExpired: the token was real, but too old.
	ErrExpired = errors.New("confirm: the confirmation token has expired")
	// ErrDifferentChange: the token approves some other change (another tool,
	// another account, another target, or other values).
	ErrDifferentChange = errors.New("confirm: the confirmation token was issued for a different change")
	// ErrStateChanged: the target is no longer what the preview showed.
	ErrStateChanged = errors.New("confirm: the target changed after the preview")
)

// Change describes one concrete change to one target.
type Change struct {
	// Tool is the name of the write tool the approval is for. A token from
	// the preview of "add a note" cannot be used to change dates.
	Tool string
	// AccountID is the connected account that previewed the change. A token
	// previewed on one account is worthless on another.
	AccountID string
	// Target names the thing being changed, for example "booking:12345".
	Target string
	// Values are the new values, exactly as they will be written.
	Values map[string]string
	// Before is a description of the target as the preview saw it, for
	// example its current dates. If the target has changed since, the commit
	// is refused, because the person approved a change to something that no
	// longer exists in that form.
	Before string
}

// Signer issues and checks confirmation tokens.
type Signer struct {
	keys *secret.Keyring
	ttl  time.Duration
	now  func() time.Time
}

// NewSigner returns a Signer whose tokens are valid for ttl. now is the clock
// to use; pass time.Now outside tests.
func NewSigner(keys *secret.Keyring, ttl time.Duration, now func() time.Time) *Signer {
	return &Signer{keys: keys, ttl: ttl, now: now}
}

// payload is what a token contains. The field names are short because the
// token passes through the model's context, where every character costs.
type payload struct {
	Version int    `json:"v"`
	ID      string `json:"id"`  // random; recorded when spent, so a token works once
	Expires int64  `json:"exp"` // Unix seconds
	Change  string `json:"chg"` // hash of tool + account + target + values
	State   string `json:"st"`  // hash of Before
}

// Issue returns a confirmation token for c and the time it stops working.
func (s *Signer) Issue(c Change) (token string, expiresAt time.Time, err error) {
	expiresAt = s.now().Add(s.ttl).Truncate(time.Second)
	body, err := json.Marshal(payload{
		Version: 1,
		ID:      secret.NewID("cnf_"),
		Expires: expiresAt.Unix(),
		Change:  changeHash(c),
		State:   stateHash(c),
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("confirm: encoding token: %w", err)
	}
	return s.keys.SignTicket(ticketPurpose, body), expiresAt, nil
}

// Check decides whether token approves exactly the change c.
//
// On success it returns the token's id and expiry. The caller must then
// record the id as spent (store.UseConfirmation) before making the change;
// that step is what limits a token to one use.
//
// The id and expiry are also returned with ErrStateChanged: the token is
// genuine, in date and for this very change, and only the target looks
// different. The caller can then find out whether the difference is the
// token's own doing, a change it has already made.
func (s *Signer) Check(token string, c Change) (id string, expiresAt time.Time, err error) {
	body, err := s.keys.OpenTicket(ticketPurpose, strings.TrimSpace(token))
	if err != nil {
		return "", time.Time{}, ErrInvalid
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil || p.Version != 1 || p.ID == "" {
		return "", time.Time{}, ErrInvalid
	}
	expiresAt = time.Unix(p.Expires, 0).UTC()
	if !s.now().Before(expiresAt) {
		return "", time.Time{}, ErrExpired
	}
	// Order matters for the message the person sees: "this token is for a
	// different change" is checked before "the booking changed meanwhile".
	if !secret.Equal(p.Change, changeHash(c)) {
		return "", time.Time{}, ErrDifferentChange
	}
	if !secret.Equal(p.State, stateHash(c)) {
		return p.ID, expiresAt, ErrStateChanged
	}
	return p.ID, expiresAt, nil
}

// changeHash reduces "which tool, whose account, which target, which new
// values" to one fixed-length value.
func changeHash(c Change) string {
	// Map iteration order is random in Go, so the keys are sorted to make
	// the same change always produce the same hash.
	keys := make([]string, 0, len(c.Values))
	for k := range c.Values {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := []string{c.Tool, c.AccountID, c.Target}
	for _, k := range keys {
		parts = append(parts, k, c.Values[k])
	}
	return hashParts(parts)
}

func stateHash(c Change) string {
	return hashParts([]string{c.Target, c.Before})
}

// hashParts hashes a list of strings so that different lists can never
// produce the same input. Each part is written with its length in front;
// without that, ("ab", "c") and ("a", "bc") would both become "abc".
func hashParts(parts []string) string {
	h := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}
