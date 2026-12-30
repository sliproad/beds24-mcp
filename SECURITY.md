# Security

This is a demo. It is built with the care a production connector needs, but
it is run for demonstrations with test accounts and invented guests, and it
has not had an independent security review.

## Reporting a problem

Write to <support@sliproad.dev>. Please do not open a public issue for
something that could put a connected account at risk. Say what you found and
how to reproduce it.

## What the server protects, and how

| What | How |
| --- | --- |
| Beds24 credentials of connected accounts | Encrypted with AES-256-GCM before they are stored, bound to the account they belong to. The key is not in the database. |
| Tokens this server issues | Random, 256 bits. Only their SHA-256 is stored. Access tokens last an hour; refresh tokens are replaced on every use, and a reused one ends the connection. |
| Sign-in | OAuth 2.1 authorization code flow with PKCE (S256). Return addresses must match what the app registered, exactly. Tokens are issued for this server's address only. |
| The connect page | No scripts, cannot be framed, refuses forms sent from other sites, and always shows where the browser goes next. |
| Changes to bookings | Two calls: a preview that returns a signed, single-use, ten-minute token for one exact change, and a write that refuses without it. |
| The view shown inside a conversation | One file with no outside resources, so its frame can be denied all network access. It can only ask the app to call this connector's tools, and a write still needs the token from a preview. It acts only on a real press of its button, and shows everything from a booking as text, never as markup. |
| One account from another | Every request is tied to the account its token was issued for. There is no way to name another account. |
| Guest data | Not stored and not logged. E-mail addresses, phone numbers and postal addresses are not passed on to the assistant. |
| The server itself | Runs as an unprivileged user. Downloads of app metadata go to public internet addresses only. Sign-in endpoints are rate limited per address. |

## What it does not do

- It does not verify who is behind an app that registered itself. The connect
  page says so, and shows the address the browser will be sent to.
- It does not stop a person from approving a change they did not read. The
  preview exists so that there is something to read, in the conversation or
  on the card with the "Confirm change" button.
- It does not decide what an app does with the view. An app may run a tool
  call that comes from the view without asking the person again (Claude
  does), which is why the button in the view is treated as the confirmation.
- It keeps its rate limits in memory, on one machine. They slow down guessing
  and flooding from one address; they are not a defence against a
  distributed attack.
