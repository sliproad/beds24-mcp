#!/bin/sh
# Shows what the Beds24 API answers to each call this connector makes.
#
# It prints the SHAPE of every answer: the name of each field and its JSON
# type. It never prints a value, so the output contains no guest, no price
# and no token, and can be pasted into an issue or a document as it is.
#
# Every request is a GET with valid credentials. Nothing in the account is
# created, changed or deleted, and nothing is sent that Beds24 would have to
# refuse. A run makes at most seven requests and uses about seven of the 100 API
# credits an account may spend per five minutes.
#
# Usage:
#   BEDS24_REFRESH_TOKEN=... scripts/beds24-explore.sh
#   BEDS24_TOKEN=...         scripts/beds24-explore.sh    # reuse an access token
#
# An access token is valid for 24 hours. When you run this more than once,
# pass the token from the first run as BEDS24_TOKEN instead of asking Beds24
# for a new one every time; the first run prints how.
#
# Needs curl and jq. docs/beds24-api.md explains what the fields mean.
set -eu

API="${BEDS24_BASE_URL:-https://api.beds24.com/v2}"
if [ -z "${BEDS24_TOKEN:-}" ] && [ -z "${BEDS24_REFRESH_TOKEN:-}" ]; then
    echo "Set BEDS24_REFRESH_TOKEN (or BEDS24_TOKEN) to a credential of a test account." >&2
    exit 2
fi

# Answers are kept for a moment in a private folder and deleted on exit. The
# folder is named explicitly so that TMPDIR is honoured on macOS as well.
tmp="$(mktemp -d "${TMPDIR:-/tmp}/beds24-explore.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT

# day N prints the date N days from today (UTC) as YYYY-MM-DD. The first form
# is for GNU date (Linux), the second for BSD date (macOS).
day() { date -u -d "$1 days" +%F 2>/dev/null || date -u -v"$1"d +%F; }

# The jq program that turns an answer into its shape. For every value that is
# not itself a list or an object it prints "path: type". Positions in a list
# are written [], and keys that are data rather than names (a date, a unit
# number) are written <date> and <n>, so that a list of fifty bookings and a
# calendar of ninety days both come out as one short list of fields.
shape='
def name:
  if type == "number" then "[]"
  elif test("^[0-9]{4}-[0-9]{2}-[0-9]{2}$") then "<date>"
  elif test("^[0-9]+$") then "<n>"
  else . end;
[ paths as $p
  | getpath($p) as $v
  | ($v | type) as $t
  | select(($t != "object" and $t != "array") or ($v | length) == 0)
  | { field: ($p | map(name) | join(".")),
      type: (if $t == "array" then "empty list" elif $t == "object" then "empty object" else $t end) } ]
| group_by(.field)
| map("  \(.[0].field): \(map(.type) | unique | join(" or "))")
| .[]'

# call LABEL PATH [curl options...] makes one request and prints its shape.
call() {
    label="$1"
    path="$2"
    shift 2
    status="$(curl -sS --max-time 30 -o "$tmp/body" -D "$tmp/headers" -w '%{http_code}' "$@" "$API$path")"
    cost="$(tr -d '\r' < "$tmp/headers" | awk 'tolower($1) == "x-request-cost:" { print $2 }')"
    printf '\n== %s\nGET %s\nHTTP %s, cost: %s credits\n' "$label" "$path" "$status" "${cost:-not reported}"
    jq -r "$shape" "$tmp/body" 2>/dev/null || echo "  (the answer is not JSON)"
}

# --- 1. A refresh token buys an access token ---------------------------------
token="${BEDS24_TOKEN:-}"
if [ -z "$token" ]; then
    call "Access token from a refresh token" "/authentication/token" -H "refreshToken: $BEDS24_REFRESH_TOKEN"
    token="$(jq -r '.token // empty' "$tmp/body")"
    if [ -z "$token" ]; then
        # Say why, in Beds24's words. An error message holds no secret.
        printf 'No access token came back. Beds24 said: %s\n' "$(jq -r '.error // "nothing"' "$tmp/body" 2>/dev/null)" >&2
        exit 1
    fi
    printf '  To reuse this token for the next 24 hours, run this once in your shell:\n'
    printf '    export BEDS24_TOKEN="$(curl -s -H "refreshToken: $BEDS24_REFRESH_TOKEN" %s/authentication/token | jq -r .token)"\n' "$API"
    printf '  (That asks for one more token. It is not printed, only stored in the variable.)\n'
fi

# --- 2. What the token may do -------------------------------------------------
call "What the access token may do" "/authentication/details" -H "token: $token"
printf '  scopes of this token: %s\n' "$(jq -r '.token.scopes // [] | join(", ")' "$tmp/body")"

# --- 3. The data calls --------------------------------------------------------
all_statuses='status=confirmed&status=request&status=new&status=cancelled&status=black&status=inquiry'

call "Properties with their room types" "/properties?includeAllRooms=true" -H "token: $token"
call "Bookings without dates (Beds24 decides the period: upcoming only)" "/bookings" -H "token: $token"
call "Bookings of every status that ended in the last 60 days or later" "/bookings?$all_statuses&departureFrom=$(day -60)" -H "token: $token"
call "Availability for the next seven nights" "/inventory/rooms/availability?startDate=$(day +0)&endDate=$(day +6)" -H "token: $token"
call "Occupancy for the next seven nights (beta endpoint)" "/inventory/rooms/unitBookings?startDate=$(day +0)&endDate=$(day +6)" -H "token: $token"

# Refusals (an unknown token, a missing token, an account without API
# approval) are deliberately not provoked here. docs/beds24-api.md shows what
# they look like.

printf '\nDone. Only field names and types were printed.\n'
