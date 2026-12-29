-- Everything the server remembers between requests lives in these six tables.
--
-- Two rules apply to all of them:
--   1. Secrets a client shows us (authorization codes, access tokens, refresh
--      tokens) are stored only as SHA-256 hashes. Reading this database does
--      not give anyone a usable token.
--   2. Secrets we need to use ourselves (the vendor credentials) are stored
--      encrypted with AES-256-GCM. The key is not in this file.
--
-- All times are Unix seconds in UTC.

-- Apps that registered themselves through Dynamic Client Registration
-- (RFC 7591). Apps that identify themselves with a metadata URL instead are
-- not stored here: their details live at that URL.
CREATE TABLE IF NOT EXISTS clients (
    client_id     TEXT PRIMARY KEY,
    client_name   TEXT NOT NULL,
    redirect_uris TEXT NOT NULL,          -- JSON array of strings
    created_at    INTEGER NOT NULL,
    last_used_at  INTEGER NOT NULL
);

-- One row per connected vendor account. A row is created each time a person
-- completes the connect page.
CREATE TABLE IF NOT EXISTS accounts (
    account_id     TEXT PRIMARY KEY,      -- our own random id; never the vendor's
    vendor_account TEXT NOT NULL,         -- the vendor's id for the account, for logs only
    credentials    TEXT NOT NULL,         -- encrypted; bound to account_id
    created_at     INTEGER NOT NULL
);

-- A grant records one decision: "this person let this app use this account
-- with these permissions". Every code and token belongs to a grant, so
-- deleting the grant removes them all in one step.
CREATE TABLE IF NOT EXISTS grants (
    grant_id    TEXT PRIMARY KEY,
    account_id  TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    client_id   TEXT NOT NULL,
    client_name TEXT NOT NULL,
    scope       TEXT NOT NULL,            -- space-separated, e.g. "bookings:read bookings:write"
    resource    TEXT NOT NULL,            -- the MCP server URL the tokens are valid for
    created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS grants_by_account ON grants(account_id);

-- Authorization codes: the one-time value an app receives after the person
-- approves, and swaps for tokens seconds later.
CREATE TABLE IF NOT EXISTS auth_codes (
    code_hash      TEXT PRIMARY KEY,
    grant_id       TEXT NOT NULL REFERENCES grants(grant_id) ON DELETE CASCADE,
    client_id      TEXT NOT NULL,
    redirect_uri   TEXT NOT NULL,
    code_challenge TEXT NOT NULL,         -- PKCE: SHA-256 of a secret only the app knows
    expires_at     INTEGER NOT NULL,
    used_at        INTEGER                -- set on first use; a second use revokes the grant
);
CREATE INDEX IF NOT EXISTS auth_codes_by_grant ON auth_codes(grant_id);

-- Access tokens (short-lived, sent with every MCP request) and refresh tokens
-- (long-lived, swapped for a new pair when the access token runs out).
CREATE TABLE IF NOT EXISTS tokens (
    token_hash TEXT PRIMARY KEY,
    kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    grant_id   TEXT NOT NULL REFERENCES grants(grant_id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL,
    rotated_at INTEGER                    -- refresh tokens only: when it was swapped for a new one
);
CREATE INDEX IF NOT EXISTS tokens_by_grant ON tokens(grant_id);

-- Confirmation tokens that were already spent. A confirmation token approves
-- one exact change; recording its id here is what makes it work only once.
CREATE TABLE IF NOT EXISTS used_confirmations (
    confirmation_id TEXT PRIMARY KEY,
    expires_at      INTEGER NOT NULL
);
