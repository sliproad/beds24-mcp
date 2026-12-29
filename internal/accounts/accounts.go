// Package accounts is where a connected Beds24 account lives while the
// server is running.
//
// It joins three parts that otherwise know nothing of each other:
//
//   - the sign-in module, which asks "is this pasted invite code any good?"
//     (the Vendor interface, implemented in this file), and stores the
//     answer encrypted;
//   - the Beds24 client, which makes the HTTP calls;
//   - the tools, which ask for "the session of the account this request
//     belongs to" and get an object with plain methods (session.go).
//
// It is also the only place that turns Beds24's permissions into the
// connector's own two scopes.
package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sliproad/beds24-mcp/internal/beds24"
	"github.com/sliproad/beds24-mcp/internal/secret"
	"github.com/sliproad/beds24-mcp/internal/signin"
	"github.com/sliproad/beds24-mcp/internal/store"
)

// The connector's scopes: what an app can be allowed to do. They are
// deliberately few and named for what a person would recognise.
const (
	// ScopeRead covers every tool that only looks.
	ScopeRead = "bookings:read"
	// ScopeWrite covers the tools that change a booking.
	ScopeWrite = "bookings:write"
)

// Scopes describes the scopes for the connect page and the discovery files.
func Scopes() []signin.Scope {
	return []signin.Scope{
		{Name: ScopeRead, Description: "See your properties, room availability and bookings, including guest names."},
		{Name: ScopeWrite, Description: "Change the dates of a booking and add notes to it. Every change is shown as a preview first and is only made after it is confirmed."},
	}
}

// deviceName is the label Beds24 shows next to the token in the account's
// control panel, so the owner can tell which connection is which.
const deviceName = "Slip Road demo connector"

// The Beds24 permissions each scope needs. Beds24 names a permission as
// "<access>:<area>", for example "read:bookings". The person ticks them when
// creating the invite code.
var (
	// Needed by every connection. "bookings-personal" is what lets Beds24
	// return guest names; without it, searching by guest could not work.
	readNeeds = []string{"bookings", "bookings-personal", "inventory", "properties"}
	// Needed in addition, to change bookings.
	writeNeeds = []string{"bookings"}
	// Optional and not listed here: "read:bookings-financial". With it,
	// Beds24 includes the price in each booking, and the connector passes it
	// on. Without it the price is left out. Nothing else changes, so there is
	// no connector scope for it.
)

// ErrDisconnected means Beds24 no longer accepts the account's credentials:
// the owner deleted the token, or it went unused for 30 days. The only way
// forward is to connect again with a new invite code.
var ErrDisconnected = errors.New("accounts: Beds24 no longer accepts this connection")

// ErrBookingNotFound means the account has no booking with the given id.
var ErrBookingNotFound = errors.New("accounts: booking not found")

// credentials is what is stored, encrypted, for one connected account.
type credentials struct {
	RefreshToken string `json:"refresh_token"`
	// The access token is kept as well, because it is good for 24 hours and
	// asking for a new one on every request would spend the account's
	// limited request budget for nothing.
	AccessToken   string    `json:"access_token"`
	AccessExpires time.Time `json:"access_expires"`
	OwnerID       int64     `json:"owner_id"`
	// Scopes are Beds24's own permission names, as Beds24 reported them.
	Scopes []string `json:"scopes"`
}

// Manager hands out sessions for connected accounts and implements
// signin.Vendor for Beds24.
type Manager struct {
	api   *beds24.Client
	store *store.Store
	keys  *secret.Keyring
	log   *slog.Logger
	now   func() time.Time

	mu       sync.Mutex
	sessions map[string]*Session // by account id
}

// NewManager returns a Manager. now is the clock; pass time.Now outside
// tests.
func NewManager(api *beds24.Client, st *store.Store, keys *secret.Keyring, logger *slog.Logger, now func() time.Time) *Manager {
	return &Manager{
		api:      api,
		store:    st,
		keys:     keys,
		log:      logger,
		now:      now,
		sessions: make(map[string]*Session),
	}
}

// ---------------------------------------------------------------------------
// signin.Vendor
// ---------------------------------------------------------------------------

// Info returns the Beds24 texts for the connect page.
func (m *Manager) Info() signin.VendorInfo {
	return signin.VendorInfo{
		Name:           "Beds24",
		CredentialName: "invite code",
		// These are constants, so marking them as trusted HTML is safe. See
		// the warning on signin.VendorInfo.Steps.
		Steps: []template.HTML{
			`In Beds24, open <a href="https://beds24.com/control3.php?pagetype=apiv2" target="_blank" rel="noopener noreferrer">Settings, then Marketplace, then API</a>.`,
			`Create an invite code with these permissions: <strong>bookings</strong> (read and write), <strong>bookings-personal</strong> (read), <strong>inventory</strong> (read) and <strong>properties</strong> (read). To let the app look but not change anything, leave out bookings write. To let it see prices, add <strong>bookings-financial</strong> (read).`,
			`Paste the code below. A code expires 24 hours after you create it. Use a new code for each app you connect, so that you can remove them one at a time in Beds24.`,
		},
	}
}

// Connect swaps a pasted invite code for Beds24 tokens and checks that they
// carry the permissions the connector needs.
func (m *Manager) Connect(ctx context.Context, pasted string) (signin.Connection, error) {
	code := strings.TrimSpace(pasted)
	if len(code) > 512 || strings.ContainsAny(code, " \t\r\n") {
		return signin.Connection{}, &signin.UserError{Message: "That does not look like a Beds24 invite code. Copy the whole code, and nothing else, from the API page in Beds24."}
	}

	tokens, err := m.api.ExchangeInviteCode(ctx, code, deviceName)
	if err != nil {
		var apiErr *beds24.APIError
		if beds24.IsForbidden(err) && errors.As(err, &apiErr) && apiErr.Message != "" {
			// Not about the code: Beds24 refuses the account itself, and says
			// why. Its own words are the only useful thing to show.
			return signin.Connection{}, &signin.UserError{Message: "Beds24 refused the connection and gave this reason: “" + Quote(apiErr.Message) + "” Nothing was connected."}
		}
		if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && !beds24.IsRateLimited(err) {
			return signin.Connection{}, &signin.UserError{Message: "Beds24 did not accept that invite code. A code expires 24 hours after it is created, and may stop working once it has been used. Create a new one and paste it here."}
		}
		return signin.Connection{}, fmt.Errorf("exchanging invite code: %w", err)
	}

	// From here on Beds24 holds a live token for us. If we cannot use it,
	// cancel it, so that no credential is left active with nobody keeping it.
	cancelToken := func() {
		if err := m.api.DeleteRefreshToken(context.WithoutCancel(ctx), tokens.RefreshToken); err != nil {
			m.log.Warn("cancelling an unused Beds24 token", "error", err)
		}
	}

	details, err := m.api.TokenDetails(ctx, tokens.Token)
	if err == nil && !details.Valid {
		// Beds24 answers this question with HTTP 200 even for a token it
		// does not accept, so the flag has to be checked as well.
		err = errors.New("Beds24 reports the new token as not valid")
	}
	if err != nil {
		cancelToken()
		return signin.Connection{}, fmt.Errorf("reading token details: %w", err)
	}

	if missing := missingPermissions(details.Scopes, "read", readNeeds); len(missing) > 0 {
		cancelToken()
		return signin.Connection{}, &signin.UserError{Message: "This invite code is missing permissions the connector needs: " +
			strings.Join(missing, ", ") + ". Create a new invite code with those ticked and paste it here."}
	}
	// The connector's scopes follow the permissions the person chose in
	// Beds24. A code without "bookings write" gives a read-only connection.
	scopes := []string{ScopeRead}
	if len(missingPermissions(details.Scopes, "write", writeNeeds)) == 0 {
		scopes = append(scopes, ScopeWrite)
	}

	raw, err := json.Marshal(credentials{
		RefreshToken:  tokens.RefreshToken,
		AccessToken:   tokens.Token,
		AccessExpires: m.now().Add(time.Duration(tokens.ExpiresIn) * time.Second),
		OwnerID:       details.OwnerID,
		Scopes:        details.Scopes,
	})
	if err != nil {
		cancelToken()
		return signin.Connection{}, fmt.Errorf("encoding credentials: %w", err)
	}
	return signin.Connection{
		VendorAccount: strconv.FormatInt(details.OwnerID, 10),
		Credentials:   raw,
		Scopes:        scopes,
	}, nil
}

// Disconnect cancels an account's refresh token at Beds24.
func (m *Manager) Disconnect(ctx context.Context, raw []byte) error {
	var creds credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return fmt.Errorf("accounts: decoding credentials: %w", err)
	}
	if creds.RefreshToken == "" {
		return nil
	}
	return m.api.DeleteRefreshToken(ctx, creds.RefreshToken)
}

// missingPermissions returns the areas from needs for which Beds24 did not
// grant the given access ("read" or "write"). It returns them in Beds24's
// own wording, ready to show to the person.
func missingPermissions(granted []string, access string, needs []string) []string {
	var missing []string
	for _, area := range needs {
		// "all:<area>" is accepted in case Beds24 reports a combined
		// permission; the trial account reported read and write separately.
		if slices.Contains(granted, access+":"+area) || slices.Contains(granted, "all:"+area) {
			continue
		}
		missing = append(missing, area+" ("+access+")")
	}
	return missing
}

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

// Session returns the session for a connected account, loading and
// decrypting its credentials on first use.
func (m *Manager) Session(ctx context.Context, accountID string) (*Session, error) {
	m.mu.Lock()
	if session, ok := m.sessions[accountID]; ok {
		session.touch(m.now())
		m.mu.Unlock()
		return session, nil
	}
	m.mu.Unlock()

	// Not in memory: read from the database. This happens without holding
	// the lock, so a slow disk cannot hold up requests for other accounts.
	account, err := m.store.GetAccount(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("accounts: loading account: %w", err)
	}
	raw, err := m.keys.Open(account.Credentials, store.CredentialsBinding(accountID))
	if err != nil {
		return nil, fmt.Errorf("accounts: decrypting credentials: %w", err)
	}
	var creds credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, fmt.Errorf("accounts: decoding credentials: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// Two requests may have loaded the same account at once. Keep the first
	// session, so there is one token cache per account.
	if session, ok := m.sessions[accountID]; ok {
		return session, nil
	}
	session := &Session{manager: m, accountID: accountID, creds: creds, lastUsed: m.now()}
	m.sessions[accountID] = session
	return session, nil
}

// EvictIdle drops sessions that have not been used for the given time. A
// session holds decrypted credentials in memory; there is no reason to keep
// them there for an account nobody is using. Call it now and then.
func (m *Manager) EvictIdle(idle time.Duration) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, session := range m.sessions {
		if now.Sub(session.used()) > idle {
			delete(m.sessions, id)
		}
	}
}

// Quote prepares a message from Beds24 for showing to a person or a model:
// one line, and not longer than a couple of sentences. The text comes from
// Beds24's servers, not from a guest, but it is still somebody else's text.
func Quote(message string) string {
	message = strings.Join(strings.Fields(message), " ")
	const max = 300
	if runes := []rune(message); len(runes) > max {
		message = string(runes[:max]) + "…"
	}
	return message
}
