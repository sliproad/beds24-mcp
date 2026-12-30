# Beds24 MCP server (demo)

> **Demo, not production. Unofficial: not affiliated with Beds24.**
> Built by [Slip Road](https://sliproad.dev) to show what a connector for a
> property management system looks like. Use it with a test account and
> invented guests.

This server lets Claude, ChatGPT and other AI assistants work with a
[Beds24](https://beds24.com) account. A person connects their own account
once; after that the assistant can answer questions like "who arrives
tomorrow?" and, with the person's approval, change a booking.

It is a remote [MCP](https://modelcontextprotocol.io) server written in Go
with the official Go SDK. It speaks Streamable HTTP, is stateless, and signs
people in with OAuth.

## Status

- [x] Server, sign-in and ten tools, with an automated test suite
- [x] Read-only run of every reading tool against a real Beds24 trial account
- [x] Deployed, at <https://sliproad-beds24-mcp.fly.dev>
- [ ] Connected from Claude and from ChatGPT
- [x] A view inside the conversation (an MCP App), run in a real browser
      against a stand-in for the app
- [x] A plugin with two skills
- [x] Invented data for a test account, and twenty prompts to test with
- [ ] The twenty prompts run in Claude and in ChatGPT, with the pass rate
- [ ] Listed in the MCP registry

## Connect in four steps

The demo runs at one address:

```
https://sliproad-beds24-mcp.fly.dev/mcp
```

Connect only to an address named in this file. It is a demo: use it with a
test account, and expect it to be restarted or taken down without notice.

1. **In Beds24**, open *Settings → Marketplace → API* and create an invite
   code with these permissions: `bookings` (read and write),
   `bookings-personal` (read), `inventory` (read), `properties` (read).
   Leave the IP address field empty.
2. **In Claude or ChatGPT**, add a custom connector with the address above.
   In ChatGPT this needs a plan that can add a custom MCP server; the free
   plan cannot.
3. **Press Connect.** A page from this server opens. Paste the invite code.
4. **Ask something**: "Which guests arrive tomorrow?"

To let the assistant look but not change anything, leave out `bookings`
write in step 1. To let it see prices, add `bookings-financial` (read).
Use a new invite code for each app you connect.

## What the assistant can do

| Tool | What it does | Changes data |
| --- | --- | --- |
| `list_properties` | Properties and their room types | no |
| `get_availability` | Free nights per room type, and why the others are not free | no |
| `list_arrivals_departures` | Guests arriving and leaving on a date | no |
| `get_booking` | One booking in detail | no |
| `search_bookings` | Bookings by guest name, dates, property or status | no |
| `show_bookings` | Every booking with a night in a period: who is here these days | no |
| `preview_booking_dates_change` | Works out a change of dates and returns a confirmation token | no |
| `update_booking_dates` | Makes that change, given the token | **yes** |
| `preview_booking_note` | Shows a staff note as it would be added and returns a confirmation token | no |
| `add_booking_note` | Adds that note, given the token | **yes** |

The connector cannot create, cancel or delete a booking: the server contains
no code that asks Beds24 for it. A separate program in this repository does
create invented bookings, in a test account, for demonstrations; see
[Invented data for a test account](#invented-data-for-a-test-account). It is
not part of the server.

## How a change is confirmed

An assistant can be wrong, and it can be talked into things by text it reads.
So no single call changes a booking.

1. The assistant calls a **preview** tool. The server loads the booking,
   works out the exact change, checks that it is possible, and returns a
   summary to show the person together with a **confirmation token**.
2. The assistant calls the **write** tool with the same values and the token.
   The server works everything out again from scratch and makes the change
   only if the token matches.

A token is valid for ten minutes, for one use, for one account, for one tool,
for exactly the values that were previewed, and only while the booking is
still as the preview saw it. Anything else is refused and nothing is written.
`internal/app/write_safety_test.go` tries each way around this and runs in CI
under the step "A write without a valid confirmation token is refused".

Two things the preview tells the person, because Beds24 will not:

- Beds24 does not recalculate the price when dates change.
- Beds24 does not check availability when a booking is changed. The server
  checks it, and only moves a booking onto nights Beds24 shows as available.

## The view inside the conversation

Claude and ChatGPT can show a page that a connector supplies, inside the
conversation. The extension to MCP that makes this possible is called
[MCP Apps](https://github.com/modelcontextprotocol/ext-apps). This connector
has one such page, and it draws two things.

![A chart of one week's bookings by room and night. One stay is selected, and under it is the preview of one more night with a Confirm change button.](docs/view.png)

**A chart of bookings**, for `show_bookings`: rooms down the side, nights
across, one bar per stay. Pressing a stay shows its details and offers
*Extend by one night*.

**A confirmation card**, for the two preview tools: the change night by
night, what it adds and takes away, the warnings, and a **Confirm change**
button.

Pressing the button makes the change, and the rules of the section above
hold unchanged. The page cannot reach Beds24 or this server by itself. It
asks the app to call the write tool with the values and the token from the
preview, and the server checks that token exactly as it does for the
assistant. What changes is who says yes: a person pressing a button, instead
of an assistant reporting that the person agreed.

That button is the whole confirmation: Claude runs a tool call that comes
from a connector's own page without asking again. The page is built for
that:

- only a real press counts, never a click made by a script;
- everything from a booking is put on the page as text, so a guest who
  writes markup into a name gets it shown and nothing else;
- the page is one file, compiled into the server, and loads nothing from
  anywhere, so the frame it runs in is denied all network access;
- a preview that has expired, or that the assistant has already acted on,
  says so and changes nothing.

The page takes the app's theme, colours and fonts when the app offers them,
so one file serves Claude and ChatGPT, in light and in dark.

An app that does not show views loses only the picture. Every tool still
returns its whole result as data and as text, and a change is confirmed in
the conversation as before.

The page is `internal/tools/view.html`; `internal/tools/view.go` explains how
it reaches an app.

## The plugin

The folder `plugin` is a plugin for Claude. It names this connector, so
installing it adds the connector too, and it adds two skills: instructions
that Claude follows when a request matches them.

| Skill | Say something like | What Claude then does |
| --- | --- | --- |
| `morning-arrivals-check` | "Run the morning arrivals check." | Lists today's arrivals and departures, reads each arriving booking, and points out same-day turnovers, late arrivals and guests' requests. Reads only. |
| `extend-a-stay` | "Extend the Smith stay by one night." | Finds the booking, previews the new dates with an availability check, shows what will change and what will not (the price), and makes the change only after a yes. |

The plugin names the demo's public address.

In Claude Code:

```sh
/plugin install beds24-demo --marketplace sliproad/beds24-mcp
```

In the Claude apps, add a plugin marketplace with the address
`sliproad/beds24-mcp`, or zip the `plugin` folder and upload it. The
connector then appears among the plugin's connectors; press Connect there
and paste a Beds24 invite code, as in the four steps above.

`internal/app/plugin_test.go` fails when a skill names a tool the server does
not have, or when the plugin's address and `fly.toml` disagree.

## How sign-in works

Beds24 has no OAuth for other people's apps. It has invite codes: the account
owner creates one and whoever holds it can get API tokens. This server puts
an OAuth sign-in in front of that:

1. The assistant asks the server for data and is told to sign in (HTTP 401).
2. It opens this server's connect page in the person's browser.
3. The person pastes a Beds24 invite code there, once.
4. The server swaps the code for Beds24 tokens and stores them encrypted.
5. The assistant receives this server's own tokens, never Beds24's.

Access tokens last an hour. Refresh tokens last 30 days, are replaced on
every use, and a reused one ends the connection. When an app disconnects, or
has not used its connection for 30 days, the stored Beds24 credentials are
deleted here and cancelled at Beds24.

The sign-in code lives in `internal/signin` and knows nothing about Beds24,
so that the next demo can reuse it.

## What is stored and what is logged

**Stored**, in one SQLite file:

- the Beds24 tokens of each connected account, encrypted (AES-256-GCM)
- SHA-256 hashes of the tokens this server issued (never the tokens)
- the apps that registered, and their return addresses

No bookings, no guest names, no prices. Every answer is fetched from Beds24
when it is asked for.

**Logged**: which tool ran, for which connection, how it ended and how long
it took. Not the arguments and not the results, so no guest data reaches the
logs. Tokens and invite codes are never logged.

Guest e-mail addresses, phone numbers and postal addresses are not passed on
to the assistant at all, although Beds24 returns them.

## Run it locally

You need Go 1.27. If yours is older than the version in `go.mod`, the `go`
command downloads the right one by itself.

```sh
git clone https://github.com/sliproad/beds24-mcp.git
cd beds24-mcp
export ENCRYPTION_KEY="$(openssl rand -base64 32)"
go run ./cmd/beds24-mcp
```

The server listens on <http://localhost:8080>; the MCP address is
`http://localhost:8080/mcp`. Open the first address in a browser to see that
it runs. The key above is new every time, so connections do not survive a
restart; put a fixed key in a `.env` file to keep them (see `.env.example`).

Hosted assistants cannot reach `localhost`. To try the local server use an
MCP client on the same machine, for example Claude Code:

```sh
claude mcp add --transport http beds24 http://localhost:8080/mcp
```

## Tests

```sh
go test -race ./...
```

The tests need no network and no Beds24 account. They start the real server
in-process, sign in through the real connect page, and call the tools with
the SDK's own MCP client. Beds24 is replaced by `internal/beds24test`, an
in-memory copy of the API whose behaviour was checked against the real one.

Two more tests run against the real Beds24 API and only read. They are
skipped unless you give them the refresh token of a test account:

```sh
BEDS24_REFRESH_TOKEN=... go test ./internal/beds24 ./internal/app -run TestLiveReadOnly -v
```

The second of them cannot write even by mistake: it lets `GET` requests
through to Beds24 and blocks everything else.

Run them rarely. Together they make 24 requests to a real account, and a
vendor's API is not a test bench: see [CLAUDE.md](CLAUDE.md) for the rule
this project follows.

One more test shows the view in a real browser and presses its buttons. It
needs Chrome and Node.js and opens a local port, so it also runs only when
asked for:

```sh
VIEW_BROWSER=1 go test ./internal/app -run TestViewInABrowser -v
```

The page it loads is the one the server hands out, and every tool call the
page makes goes to the real server. Beds24 is the stand-in again, and Claude
or ChatGPT is `internal/app/testdata/view-host.html`, a page that plays the
app's part. Add `VIEW_SHOTS=some/folder` to keep a picture of every state;
`docs/view.png` is one of them.

## Invented data for a test account

A new Beds24 account is empty and offers nothing for sale, so the connector
has nothing to show. One program fills such an account with the bookings of
a small guest house, every one of them invented:

```sh
go run ./cmd/beds24-demo-data
```

It asks for an invite code from the test account. Create that code with
read and write ticked for `bookings`, `bookings-personal`,
`bookings-financial`, `inventory` and `properties`. The program then

1. names the account's property Harbor House and gives it three room types
   (where the account already holds a booking of somebody's, it leaves that
   property as it is and makes its own beside it);
2. opens the calendar for sale for 60 nights, with a price per room type;
3. creates ten bookings around today: guests already in the house, two who
   arrive today, two who arrive tomorrow, and one stay that can be extended
   by exactly one night;
4. reads everything back the way the connector's tools will, and says
   whether the account is ready;
5. removes its own access to the account.

`-dry-run` prints the plan with its dates and contacts nobody.

It is careful in three ways. It refuses an account with several properties,
or with more than a handful of bookings it did not make: invented guests do
not belong in an account that is in use. It adds only what is missing, so it
can be run again after a failure, and without a second invite code. And a
whole run is about eleven requests.

This program is the only code in the repository that creates anything in
Beds24. The server is built without it, which
`TestServerIsBuiltWithoutTheCodeThatCreatesBookings` checks, and it is not in
the container image. Its three calls that write follow Beds24's API
description and had not been run against the live API when this was written
(30 December 2026). Against the stand-in,
`TestDemoDataAnswersTheDemoQuestions` runs the program on an account as
Beds24 hands it out, connects to it through the real sign-in, and asks the
server the questions of a demonstration.

Run again later, the program puts its own bookings back as planned: dates
that were moved and notes that were added while trying the connector out.
That makes a demonstration, and the test below, repeatable. A later run
needs access to the account again: either a new invite code, or
`-keep-access` on the first run, which keeps the program's access in
`data/demo-data.token` (a folder git ignores) until `-forget` removes it.

## Twenty prompts

[docs/prompts.md](docs/prompts.md) lists twenty things a person at a front
desk would type, each with what should happen: thirteen that look things up
and seven that change a booking or try to, among them a cancellation the
connector cannot do and a guest's comment that tries to give the assistant
orders. They are written for the invented data above, and the pass rate in
Claude and in ChatGPT is recorded at the end of that page. They have not
been run yet.

## Deploy to Fly.io

The repository contains a `Dockerfile` and a `fly.toml` for one small machine
with a volume for the database.

```sh
fly apps create sliproad-beds24-mcp
fly secrets set ENCRYPTION_KEY="$(openssl rand -base64 32)"
fly deploy --ha=false --build-arg VERSION="$(git rev-parse --short HEAD)"
```

`--ha=false` asks for one machine and not two: the database is a file on one
volume, and a volume belongs to one machine.

If you use another app name, change `app` and `PUBLIC_URL` in `fly.toml` to
match: assistants compare the address you give them with the one the server
reports, character by character.

Keep a copy of the encryption key somewhere safe. Without it the stored
credentials cannot be read, and every account has to connect again.

## The listing in the MCP registry

`server.json` describes the server for the
[official MCP registry](https://registry.modelcontextprotocol.io), which is
where directories and apps find servers. It is not published yet.

Publishing is done by the workflow "Publish to the MCP registry", and only
when a person starts it from the Actions tab: a listing is a public
statement and is made on purpose, once the server is live. The workflow
first checks that the address in `server.json` answers and asks for a
sign-in, then proves to the registry that it runs in this repository, which
is what entitles it to a name starting with `io.github.sliproad/`. No key or
password is stored for it.

## Settings

All settings are environment variables. `.env.example` explains each one.

| Variable | Default | Meaning |
| --- | --- | --- |
| `ENCRYPTION_KEY` | none, required | 32 random bytes in base64; encrypts stored credentials |
| `PUBLIC_URL` | `http://localhost:PORT` | The server's public address, scheme and host only |
| `PORT` | `8080` | Port to listen on |
| `DATABASE_PATH` | `data/beds24-mcp.db` | The SQLite file |
| `CLIENT_IP_HEADER` | empty | Header with the visitor's IP address, set by a trusted proxy (`Fly-Client-IP` on Fly.io) |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

## Where things are

| Folder | What is in it |
| --- | --- |
| `cmd/beds24-mcp` | The program: read settings, serve HTTP, stop cleanly |
| `cmd/beds24-demo-data` | A second program: invented data for a test account |
| `internal/app` | Puts the parts together; the end-to-end tests live here |
| `internal/signin` | The OAuth sign-in: connect page, tokens, app registration |
| `internal/tools` | The ten tools and what they tell the assistant, and the view |
| `internal/accounts` | One connected Beds24 account: its tokens and its calls |
| `internal/beds24` | A small client for the Beds24 API V2 |
| `internal/confirm` | The confirmation token for the two-step writes |
| `internal/store` | The SQLite database |
| `internal/secret` | Encryption, signatures, random tokens |
| `internal/httpserver` | Routes, security headers, health check |
| `internal/beds24test` | The in-memory Beds24 used by the tests |
| `internal/demodata` | The invented data, and how it gets into a test account |
| `plugin` | The Claude plugin: the connector's address and two skills |
| `docs` | What the Beds24 API answers, call by call, and the twenty test prompts |
| `scripts` | A read-only script that prints the shape of each answer |

Start reading at `internal/app/app.go`. Every file explains what it is for
and why it does things the way it does.

## Things to know about Beds24

[docs/beds24-api.md](docs/beds24-api.md) records each API call the connector
makes and what Beds24 answers. These points shaped the tools, and they
surprise people:

- **"Available" means "open for sale".** A night can be unavailable although
  nobody is booked, because it is closed in the Beds24 calendar. A new
  account looks like that on every night until its calendar is set up.
  `get_availability` reports such nights as `closed`, not as `booked`.
- **Lists of bookings leave out guests who have already arrived**, unless the
  request names dates. `search_bookings` therefore always names them.
- **Prices need their own permission**, `bookings-financial`. Without it the
  tools leave the price out instead of showing zero.
- **Requests are metered**: by default 100 credits per five minutes for the
  whole Beds24 account. One tool call makes between one and five requests.

## Limits of this demo

- One machine, one SQLite file. That is right for a demo and wrong for many
  users.
- The view has been run in a browser against a stand-in for the app. Until
  the "Connected from Claude and from ChatGPT" box above is ticked, it has
  not been seen inside either of them.
- The chart shows at most 50 bookings and 92 nights, and from it only one
  change can be started: one more night. Any other change of dates is asked
  for in the conversation.
- A booking is only moved onto nights Beds24 shows as available. A night that
  is closed for sale is refused even if nobody is booked; open it in Beds24
  first, or make that change in Beds24.
- For room types with several units, availability is checked for the room
  type, not for the unit the guest is in.
- Dates in the past cannot be checked, so a booking cannot be moved onto
  them.
- Apps that return to a custom address such as `myapp://callback` cannot
  sign in. The MCP specification allows `https` and `localhost` only.

## Security

Please report a vulnerability to <support@sliproad.dev> and not in a public
issue. See [SECURITY.md](SECURITY.md).

## Licence

[MIT](LICENSE). Beds24 is a trademark of its owner; this project is not
endorsed by or connected with it.
