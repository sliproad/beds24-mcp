# Working on this repository

Rules for people and for coding assistants. An assistant that works here
reads this file first.

## Do not hammer a vendor's API

The Beds24 API belongs to Beds24, and any account used here is a guest
there. From the vendor's side a burst of test traffic looks like an attack.
It also spends the account's request budget, and it can end with API access
being switched off.

- **Live calls are for two things only:** checking once that a connection
  works, and recording a demo.
- **A connection check is a handful of requests:** get a token, read what it
  may do, list the properties. Then stop.
- **Everything else runs against the stand-in** in `internal/beds24test`:
  development, the test suite, debugging and documentation. If the stand-in
  cannot answer a question, improve the stand-in from one captured answer;
  do not go back to the live API again and again.
- **One access token a day.** A token is valid for 24 hours. Reuse it
  instead of asking for a new one on every run.
- **Never send made-up credentials** to see what a refusal looks like.
  Refusals are written down in `docs/beds24-api.md`.
- **No live calls in CI, in a loop or on a timer.**
- **Ask the owner of the account before the first live call**, say how many
  requests it will take, and ask again before any call that writes.
- **If the vendor starts refusing, stop.** Do not retry to see whether it
  has cleared. Report what it said.

What exists for the allowed cases, and what a run costs:

| Tool | Requests per run | Use it |
| --- | --- | --- |
| `scripts/beds24-explore.sh` | 7, read-only | Once for a new account |
| `go test ./internal/beds24 ./internal/app -run TestLiveReadOnly` | 24, read-only | Once after a change to the Beds24 client |
| `go run ./cmd/beds24-demo-data` | About 11, of which 3 or 4 write | Once for a new, empty test account, by its owner |

The first two are not part of the normal test run; both are skipped unless a
refresh token is given. The third creates a property's room types and ten
invented bookings. It is the account's owner who runs it, with an invite
code they made for it, and it refuses an account that is in use. An
assistant does not run it on its own.

The same rule applies to the API of any other vendor.
