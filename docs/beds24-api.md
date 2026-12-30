# The Beds24 API calls this connector makes

This is a record of what the Beds24 API V2 actually answers, written while
building the connector. It covers the calls the connector makes and, in a
section of their own at the end, the three calls that only the demo-data
program makes.

Each statement is marked with where it comes from:

- **Seen**: observed on the live API with a trial account on 28 and 29
  December 2026.
- **Described**: taken from Beds24's API description
  (<https://api.beds24.com/v2/apiV2.yaml>) or wiki
  (<https://wiki.beds24.com/index.php/API_V2.0>) and not yet run.

Every id, name and date in the examples is invented.

To see the current shape of each answer for your own account, run
`scripts/beds24-explore.sh`. It makes read-only requests and prints field
names and types, never values.

## The basics

| | |
| --- | --- |
| Base address | `https://api.beds24.com/v2` |
| Credentials | Sent in request headers, never in the URL |
| Access token | Header `token`. Valid for 24 hours (Seen: `expiresIn` 86400) |
| Refresh token | Header `refreshToken`. Valid as long as it is used at least once in 30 days (Described) |
| Invite code | Header `code`. Expires 24 hours after it was created (Described) |
| Dates | `YYYY-MM-DD`, in the property's own time zone (Described) |

**Every list comes in the same envelope** (Seen):

```json
{
  "success": true,
  "type": "booking",
  "count": 1,
  "pages": { "nextPageExists": false, "nextPageLink": null },
  "data": [ { "...": "..." } ]
}
```

Ask for the next page with `page=2`. A page past the end is an empty list,
not an error (Seen).

**Every refusal has the same body** (Seen):

```json
{ "success": false, "type": "error", "code": 403, "error": "A sentence that says why" }
```

**Requests are metered in credits**, not counted. An account may spend 100
credits per five minutes by default (Described). Each answer says what it
cost in the header `X-Request-Cost` (Seen; the API description spells it
`X-RequestCost`). The headers `X-FiveMinCreditLimit`,
`X-FiveMinCreditLimit-Remaining` and `X-FiveMinCreditLimit-ResetsIn` are
Described but were not sent to the trial account, so the connector treats the
remaining budget as unknown when they are missing.

## The calls

| Call | The connector uses it to | Cost seen |
| --- | --- | --- |
| `GET /authentication/setup` | turn a pasted invite code into tokens | not run |
| `GET /authentication/token` | renew the access token | 0.5 |
| `GET /authentication/details` | read the token's permissions when connecting | not recorded |
| `DELETE /authentication/token` | cancel the refresh token on disconnect | not run |
| `GET /properties?includeAllRooms=true` | name properties and rooms | 1.1 |
| `GET /bookings` | list, search and look up bookings | 1 |
| `GET /inventory/rooms/availability` | say which nights can be sold | not recorded |
| `GET /inventory/rooms/unitBookings` | explain why a night cannot | not recorded |
| `POST /bookings` | change the dates or notes of one booking | not run |

### `GET /authentication/setup`: invite code to tokens (Described)

Headers: `code` (the invite code) and `deviceName` (a label the owner sees in
Beds24).

```json
{ "token": "…", "expiresIn": 86400, "refreshToken": "…" }
```

Seen: an unknown code is answered with 401 `Token not valid`. Whether a code
can be used twice is not documented; the connector does not rely on either.

### `GET /authentication/token`: a new access token (Seen)

Header: `refreshToken`.

```json
{ "token": "…", "expiresIn": 86400 }
```

The refresh token does not change when it is used. Keep the access token for
its 24 hours instead of asking for a new one per request.

### `GET /authentication/details`: what a token may do (Seen)

Header: `token`.

```json
{
  "validToken": true,
  "token": { "ownerId": 100001, "scopes": ["read:bookings", "write:bookings", "read:properties"] }
}
```

A scope is `access:area`. The areas are `bookings`, `bookings-personal`,
`bookings-financial`, `inventory`, `properties`, `accounts` and `channels`
(Described). The owner picks them when creating the invite code and they
cannot be changed afterwards.

For a token Beds24 does not know, this call answers **200** with
`{"validToken": false}`, not 401. Check the field, not the status.

### `GET /properties?includeAllRooms=true` (Seen)

Room types are only included when `includeAllRooms=true` is sent. The fields
the connector reads:

| Field | Type | Meaning |
| --- | --- | --- |
| `id` | number | Property id |
| `name` | string | |
| `propertyType` | string | For example `hotel` |
| `currency` | string | For example `USD` |
| `city`, `country` | string | Country as a two-letter code |
| `checkInStart`, `checkInEnd`, `checkOutEnd` | string | `HH:MM` |
| `roomTypes[].id` | number | Room type id; this is the `roomId` of a booking |
| `roomTypes[].name` | string | |
| `roomTypes[].roomType` | string | For example `double` |
| `roomTypes[].qty` | number | How many identical units exist |
| `roomTypes[].maxPeople` | number | |

A room type has about thirty fields in all, several of them `null` when not
set (for example `minStay`).

### `GET /bookings` (Seen)

Parameters the connector sends: `id`, `propertyId`, `roomId` (each may be
repeated), `arrival`, `arrivalFrom`, `arrivalTo`, `departure`,
`departureFrom`, `departureTo`, `searchString`, `status` (may be repeated),
`page`.

The fields the connector reads:

| Field | Type | Meaning |
| --- | --- | --- |
| `id` | number | Booking id |
| `propertyId`, `roomId` | number | |
| `unitId` | number | Which unit of the room type; counted from 1 |
| `status` | string | `confirmed`, `new`, `request`, `cancelled`, `black` (a blocked period), `inquiry` |
| `subStatus` | string | |
| `arrival`, `departure` | string | Dates; `departure` is the day the guest leaves |
| `numAdult`, `numChild` | number | |
| `title`, `firstName`, `lastName` | string | Need the `bookings-personal` permission |
| `arrivalTime` | string | As the guest wrote it |
| `comments` | string | Written by the guest |
| `notes` | string | Written by staff |
| `price` | number | **Only present with the `bookings-financial` permission** |
| `channel`, `apiSource`, `referer` | string | Where the booking came from, for example `direct` / `Direct` |
| `bookingTime`, `modifiedTime` | string | |

The field names were seen on the live API. The types are the ones the API
description gives; the script shows them for your own account.

Also returned and deliberately not read: `address`, `city`, `state`,
`postcode`, `country`, `country2`, `email`, `phone`, `mobile`, `fax`,
`company`, `lang`, `message`, `groupNote`, `flagColor`, `flagText`,
`custom1` to `custom10`, `reference`, `apiReference`, `apiSourceId`,
`masterId`, `offerId`, `invoiceeId`, `roomQty`, `statusCode`, `voucher`,
`cancelTime`, `refererEditable`, `allowAutoAction`, `allowCancellation`,
`allowChannelUpdate`, `allowReview`.

How the filters behave:

- **Date filters include both ends.** `departureFrom=2027-01-14` finds a
  booking that leaves on the 14th; so does `departureTo=2027-01-14`.
- **Without a date or an id, only bookings that have not arrived yet are
  returned.** A guest who arrived two days ago and leaves today is missing,
  whatever `status` or `searchString` says. The connector therefore always
  sends a date.
- **With an `id`, that default does not apply**: the booking is found even if
  the stay is over.
- **Without `status`**, cancelled bookings are left out (Described: the
  default is `confirmed`, `request`, `new`, `black`, `inquiry`).
- **An unknown `id` is not an error**: the answer is 200 with an empty list.
- `filter=current` and `filter=departures` worked (Seen); `arrivals` and
  `new` are Described. The connector uses explicit dates instead, because
  "today" in those filters is the property's day, which the connector cannot
  see.

### `GET /inventory/rooms/availability` (Seen)

Parameters: `roomId`, `propertyId`, `startDate`, `endDate`. `endDate` is the
last night, so one night is `startDate` = `endDate`.

```json
{ "roomId": 111, "propertyId": 11, "name": "Sea view apartment",
  "availability": { "2027-01-10": false, "2027-01-11": true } }
```

- **`true` means "can be sold"**, not "nobody is booked". A night is `false`
  when every unit is booked, and also when the night is not open for sale in
  the Beds24 calendar. On a new account every night was `false`, with one
  booking in the whole account.
- **Nights before today are left out** of the answer without a word.

### `GET /inventory/rooms/unitBookings` (Seen; Beds24 marks it as beta)

Same parameters. It answers the other question: how many bookings are there.

```json
{ "roomId": 111, "propertyId": 11, "name": "Sea view apartment", "qty": "1",
  "unitBookings": { "2027-01-10": { "unassigned": 0, "1": 1 },
                    "2027-01-11": { "unassigned": 0, "1": 0 } } }
```

- Each date holds one number per unit (`"1"`, `"2"`, …) and `unassigned`.
- `qty` arrives as text here and as a number in the property list.
- **A single night is refused**: with `startDate` = `endDate` the answer is
  `Parameter endDate cannot be earlier than startDate`. Ask for two nights.

The connector uses this call only to explain a "not available": booked, or
closed for sale. It never uses it to allow a change.

A third call, `GET /inventory/rooms/calendar` with `includeNumAvail=true`,
is not used by the connector but is what shows a closed night for what it
is. It answers in date ranges: `{"from": "2027-01-10", "to": "2027-01-20",
"numAvail": 0, "minStay": 1, "override": "none"}` (Seen).

### `POST /bookings`: change one booking (Described, not run)

The body is a list. An item **with** an `id` changes that booking; an item
without one creates a booking, which the connector never sends.

```json
[ { "id": 70000001, "arrival": "2027-01-10", "departure": "2027-01-15" } ]
```

The answer is a list with one result per item:

```json
[ { "success": true, "modified": { "id": 70000001 } } ]
```

An item can fail while the HTTP status says success, with `"success": false`
and a list of `errors` (`field`, `message`). Beds24 does not check
availability and does not recalculate the price when a booking is changed
this way (Described).

## Calls that only the demo-data program makes (Described, not run)

`cmd/beds24-demo-data` fills an empty test account with invented data. The
connector never makes these calls. Everything in this section comes from the
API description; none of it has been seen on the live API. The program reads
every answer tolerantly for that reason, checks its work by reading it back,
and passes on Beds24's own words when it is refused.

All three take a list and answer `201` with one result per item, in the same
shape as a change to a booking:

```json
[ { "success": true, "new": { "id": 70000001 } } ]
```

An item can fail on its own, with `"success": false` and a list of `errors`.

**`POST /properties`** (Beds24 marks it Beta). An item without an `id`
creates a property; with one it changes that property. `roomTypes` inside an
item works the same way for room types.

```json
[ { "id": 11, "name": "Harbor House",
    "roomTypes": [ { "id": 111, "name": "Sea view apartment", "qty": 1, "maxPeople": 4 },
                   { "name": "Double room", "roomType": "double", "qty": 2, "maxPeople": 2 } ] } ]
```

Not known: whether room types can be given in the same request that creates
the property. The program creates the property first and adds them in a
second request.

**`POST /inventory/rooms/calendar`** sets per-night values for date ranges,
both ends included.

```json
[ { "roomId": 111,
    "calendar": [ { "from": "2027-01-09", "to": "2027-03-09", "numAvail": 1, "minStay": 1, "price1": 120 } ] } ]
```

Not known: whether `numAvail` is the number of units on offer before or after
bookings are counted (the description only says it "may be negative in some
circumstances, such as if a room is overbooked"), and whether a night also
needs a price before `GET /inventory/rooms/availability` reports it as
available. The program opens the calendar before it creates any booking and
sets a price as well, so that either reading gives the same result.

**`POST /bookings` without an `id`** creates a booking. `roomId`, `arrival`
and `departure` are required.

```json
[ { "roomId": 111, "status": "confirmed", "arrival": "2027-01-10", "departure": "2027-01-14",
    "numAdult": 2, "numChild": 0, "firstName": "Emma", "lastName": "Smith",
    "arrivalTime": "10:00 PM", "comments": "We land late.", "price": 480 } ]
```

Not known: whether an arrival date in the past is accepted (the program
sends the guests who are already in the house in a request of their own, so
that a refusal there does not take the other bookings with it), and whether
names and prices need the write permission for `bookings-personal` and
`bookings-financial`. The invite code for the program should have both.

## Refusals

| Answer | When | What the connector does |
| --- | --- | --- |
| 401 `Token not valid` | Unknown or expired access token, refresh token or invite code (Seen) | Renews the access token once; if the refresh token is refused too, asks the person to connect again |
| 401 `Token is missing` | No `token` header (Seen) | Cannot happen in normal use |
| 200 `{"validToken": false}` | `/authentication/details` with an unknown token (Seen) | Treats it as a refusal |
| 403 `API access becomes available once the account has been approved. Contact support to ask for approval` | Beds24 has switched API access off for the whole account. Seen on 29 December 2026 on a trial account whose API had worked the day before | Passes Beds24's sentence on; does not ask the person to connect again, because the stored tokens work again once Beds24 allows it |
| 429 (status assumed) | The account's credits are used up. The limit is Described; the refusal itself has not been seen | Says how long to wait |
| 200 with an empty list | A booking id that does not exist, or belongs to another account (Seen) | "There is no booking with that id in this account" |

## Not yet verified against the live API

- The three calls of the demo-data program, described in their own section.
- The successful exchange of a real invite code, and whether a code works
  more than once.
- `POST /bookings` and `DELETE /authentication/token`.
- What a call answers when the token lacks the permission for it.
- More than one page of results.
- Looking up a cancelled booking by id.
- The HTTP status of the single-night refusal of `unitBookings` (only its
  message was recorded).
