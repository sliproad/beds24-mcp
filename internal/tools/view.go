package tools

import (
	"context"
	"crypto/sha256"
	_ "embed" // for the go:embed line below
	"encoding/hex"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The connector's view.
//
// Some apps can show more than the assistant's words: a page supplied by the
// connector, drawn inside the conversation. The protocol extension for this
// is called MCP Apps (https://github.com/modelcontextprotocol/ext-apps), and
// Claude and ChatGPT both implement it. This connector has one such page,
// view.html, and it draws two things:
//
//   - a booking chart for show_bookings: rooms down the side, nights across,
//     one bar per stay;
//   - a card with a "Confirm change" button for the two preview tools.
//
// How the pieces meet, in the order things happen:
//
//  1. The description of a tool names the page (viewToolMeta).
//  2. The app fetches the page from this server, as an MCP resource
//     (registerView), and shows it in a sandboxed frame.
//  3. The app hands the tool's result to the page, and the page draws it.
//  4. When the person presses "Confirm change", the page asks the app to
//     call the matching write tool with the values and the confirmation
//     token from the preview.
//
// Nothing about the safety of a write changes. The page has no way to reach
// Beds24 or this server by itself: it can only ask the app to call a tool,
// and the tool checks the confirmation token exactly as it does for the
// assistant (spendConfirmation in write.go). What changes is who says yes: a
// person pressing a button, instead of a model reporting that the person
// agreed.
//
// An app that knows nothing of views ignores the extra keys. Every tool
// still returns its whole result as data and as text, so the assistant can
// say in words what the page would have shown.

// viewHTML is the page, compiled into the program. It is one file with its
// styles and script inside and loads nothing from anywhere, so the frame it
// runs in can be forbidden to make network requests at all.
//
//go:embed view.html
var viewHTML string

const (
	// viewMIMEType marks an MCP resource as a page for an app to display.
	viewMIMEType = "text/html;profile=mcp-app"

	// viewURIPrefix and viewURISuffix surround a fingerprint of the page.
	// "ui://" is the scheme the extension reserves for pages.
	viewURIPrefix = "ui://beds24-mcp/view."
	viewURISuffix = ".html"
)

// ViewURI is the address of the page among this server's resources.
//
// It contains a fingerprint of the page's content. Apps may keep a copy of a
// page for as long as its address stays the same, so an address that changes
// with the content is what makes them fetch a new version after a deploy.
var ViewURI = viewURIPrefix + fingerprint(viewHTML) + viewURISuffix

// fingerprint returns the first ten hex digits of the SHA-256 of text: far
// more than enough to tell two versions of one page apart.
func fingerprint(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:10]
}

// viewToolMeta is what a tool carries in its description about the view:
// "show my result in it" (draws), "it may call me" (called), both or neither.
func viewToolMeta(draws, called bool) mcp.Meta {
	meta := mcp.Meta{}
	ui := map[string]any{}
	if draws {
		// The key the MCP Apps specification defines.
		ui["resourceUri"] = ViewURI
		// The same under the key earlier drafts used. The specification's
		// own server library still sends both, for apps that read the old
		// one.
		meta["ui/resourceUri"] = ViewURI
	}
	if called {
		// Who may call the tool: the model and the view. This is the
		// specification's default; it is written out for the tools the view
		// does call, so that nobody has to rely on a default for the button
		// that confirms a change.
		ui["visibility"] = []string{"model", "app"}
		// ChatGPT's older name for the same permission. Its documentation
		// calls the key legacy and, on another page, still required for a
		// tool that a view calls. Sending it costs nothing elsewhere: apps
		// ignore keys they do not know.
		meta["openai/widgetAccessible"] = true
	}
	if len(ui) > 0 {
		meta["ui"] = ui
	}
	return meta
}

// viewResourceMeta tells the app how to frame the page.
func viewResourceMeta() mcp.Meta {
	return mcp.Meta{
		"ui": map[string]any{
			// The page may contact no other server and load nothing from
			// one. Leaving "csp" out means the same; writing the empty lists
			// states it, for anyone who reviews what the page asks for.
			"csp": map[string]any{
				"connectDomains":  []string{},
				"resourceDomains": []string{},
			},
			// Ask the app to draw its own border and background around the
			// page, so that it reads as a card that belongs to the answer.
			"prefersBorder": true,
		},
	}
}

// registerView adds the page to the server's resources.
func registerView(server *mcp.Server) {
	read := func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			// The page is the same for everyone and holds no account data,
			// and its address changes whenever its content does. An app may
			// therefore keep it for a day, and share the copy.
			Cacheable: mcp.Cacheable{TTLMs: 24 * 60 * 60 * 1000, CacheScope: "public"},
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: viewMIMEType,
				Text:     viewHTML,
				Meta:     viewResourceMeta(),
			}},
		}, nil
	}

	const description = "The page this connector shows inside a conversation: a chart of bookings by room and night, and the card on which a person confirms a change to a booking."
	server.AddResource(&mcp.Resource{
		URI:         ViewURI,
		Name:        "bookings-view",
		Title:       "Bookings",
		Description: description,
		MIMEType:    viewMIMEType,
		Meta:        viewResourceMeta(),
	}, read)

	// A conversation that started before a deploy may still hold the address
	// of the previous version of the page. Answer any earlier address with
	// the current page: an old chart that draws with the new page is better
	// than a blank frame.
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: viewURIPrefix + "{fingerprint}" + viewURISuffix,
		Name:        "bookings-view-earlier",
		Title:       "Bookings (earlier addresses)",
		Description: "Earlier addresses of the bookings page. Each one returns the current page.",
		MIMEType:    viewMIMEType,
	}, read)
}
