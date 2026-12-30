// Package app builds the server out of its parts.
//
// It exists so that the program (cmd/beds24-mcp) and the end-to-end tests
// assemble exactly the same thing. Reading New from top to bottom is the
// quickest way to see how the pieces fit:
//
//	config ─┬─> store ───────────────┐
//	        ├─> keyring ─────────────┤
//	        └─> Beds24 client ──> accounts ──┬──> sign-in server ─┐
//	                                         └──> tools ──> MCP ──┴──> HTTP handler
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sliproad/beds24-mcp/internal/accounts"
	"github.com/sliproad/beds24-mcp/internal/beds24"
	"github.com/sliproad/beds24-mcp/internal/config"
	"github.com/sliproad/beds24-mcp/internal/confirm"
	"github.com/sliproad/beds24-mcp/internal/httpserver"
	"github.com/sliproad/beds24-mcp/internal/secret"
	"github.com/sliproad/beds24-mcp/internal/signin"
	"github.com/sliproad/beds24-mcp/internal/store"
	"github.com/sliproad/beds24-mcp/internal/tools"
)

// Notice is shown on every page and in the README. The demo spec requires
// both statements wherever the connector presents itself.
const Notice = "Demo, not production. Unofficial: not affiliated with Beds24."

// ServiceName is how the connector names itself to people: on its pages and
// in the metadata apps read. It is a name, so sentences add their own "the".
const ServiceName = "Slip Road demo connector for Beds24"

// How long a confirmation token from a preview tool stays valid. Long enough
// for a person to read the preview and answer; short enough that the booking
// is unlikely to have changed.
const confirmationTTL = 10 * time.Minute

// How long an idle account's decrypted credentials are kept in memory.
const sessionIdle = 30 * time.Minute

// Options is what New needs. Only Config and Logger are required.
type Options struct {
	Config  config.Config
	Version string
	Logger  *slog.Logger

	// Now is the clock. Tests replace it to move time forward.
	Now func() time.Time
	// Beds24HTTP is the HTTP client used to reach Beds24. Tests pass one
	// that answers from memory instead of the network.
	Beds24HTTP *http.Client
	// Fetcher downloads client metadata documents. Tests pass a fake; the
	// default refuses private network addresses.
	Fetcher *http.Client
}

// App is the assembled server.
type App struct {
	// Handler serves every HTTP request.
	Handler http.Handler

	store    *store.Store
	signIn   *signin.Server
	accounts *accounts.Manager
	logger   *slog.Logger
}

// New builds the server. The caller must call Close when done.
func New(o Options) (*App, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	if o.Beds24HTTP == nil {
		// Every call to Beds24 has a deadline. A tool call makes at most a
		// handful of them, which keeps the whole call far inside the four
		// minutes Claude allows a tool.
		o.Beds24HTTP = &http.Client{Timeout: 20 * time.Second}
	}
	cfg := o.Config

	// 1. Storage and keys.
	st, err := store.Open(cfg.DatabasePath)
	if err != nil {
		return nil, err
	}
	keys, err := secret.NewKeyring(cfg.EncryptionKey)
	if err != nil {
		st.Close()
		return nil, err
	}

	// 2. Beds24, and the accounts connected to it.
	api := beds24.New(cfg.Beds24BaseURL, o.Beds24HTTP, "beds24-mcp/"+o.Version+" (+"+cfg.RepositoryURL+")")
	manager := accounts.NewManager(api, st, keys, o.Logger, o.Now)

	// 3. Sign-in. The manager is the "vendor": it knows how to turn a
	//    pasted invite code into credentials.
	signIn, err := signin.New(signin.Options{
		Issuer:       cfg.PublicURL,
		Resource:     cfg.ResourceURL(),
		ServiceName:  ServiceName,
		Notice:       Notice,
		PrivacyURL:   cfg.PrivacyURL,
		SupportEmail: cfg.SupportEmail,
		Scopes:       accounts.Scopes(),
		Store:        st,
		Keys:         keys,
		Vendor:       manager,
		Logger:       o.Logger,
		Now:          o.Now,
		Fetcher:      o.Fetcher,
		ClientIP:     clientIP(cfg.ClientIPHeader),
	})
	if err != nil {
		st.Close()
		return nil, err
	}

	// 4. The MCP server and its tools.
	server := mcp.NewServer(&mcp.Implementation{
		Name:       "beds24-mcp",
		Title:      "Beds24 (unofficial demo by Slip Road)",
		Version:    o.Version,
		WebsiteURL: cfg.RepositoryURL,
		// The picture an app shows next to the connector's name. It is Slip
		// Road's mark, not Beds24's: the connector is ours and unofficial.
		Icons: []mcp.Icon{{Source: cfg.PublicURL + httpserver.IconPath, MIMEType: "image/png", Sizes: []string{"512x512"}}},
	}, &mcp.ServerOptions{
		Instructions: tools.Instructions,
		// Say exactly what this server supports: tools, and resources (the
		// one page that draws some tool results; see tools/view.go). Both
		// lists stay the same while the server runs. Naming them also
		// switches off the SDK's default "logging" capability, which the
		// protocol has deprecated.
		Capabilities: &mcp.ServerCapabilities{
			Tools:     &mcp.ToolCapabilities{},
			Resources: &mcp.ResourceCapabilities{},
		},
	})
	tools.Register(server, tools.Deps{
		Accounts:            manager,
		Confirm:             confirm.NewSigner(keys, confirmationTTL, o.Now),
		Store:               st,
		Logger:              o.Logger,
		Now:                 o.Now,
		ResourceMetadataURL: signIn.ResourceMetadataURL(),
	})

	// 5. HTTP.
	handler := httpserver.New(httpserver.Options{
		PublicURL: cfg.PublicURL,
		Version:   o.Version,
		Notice:    Notice,
		Links:     httpserver.Links{Repository: cfg.RepositoryURL, Privacy: cfg.PrivacyURL, Support: cfg.SupportEmail},
		Logger:    o.Logger,
		Store:     st,
		SignIn:    signIn,
		MCP:       server,
	})

	return &App{Handler: handler, store: st, signIn: signIn, accounts: manager, logger: o.Logger}, nil
}

// Housekeep does one round of cleaning up: delete what has expired, cancel
// credentials nobody uses any more, and forget idle sessions. The program
// calls it every few minutes.
func (a *App) Housekeep(ctx context.Context) {
	if err := a.signIn.Sweep(ctx); err != nil {
		a.logger.Error("housekeeping", "error", err)
	}
	a.accounts.EvictIdle(sessionIdle)
}

// Close releases the database.
func (a *App) Close() error {
	if err := a.store.Close(); err != nil {
		return fmt.Errorf("closing the database: %w", err)
	}
	return nil
}

// clientIP returns the function that finds a request's source address, for
// rate limiting. With a header name it trusts that header, which is correct
// only behind a proxy that always sets it (see config.ClientIPHeader). With
// no header name it returns nil, and the sign-in server falls back to the
// address of the network connection.
func clientIP(header string) func(*http.Request) string {
	if header == "" {
		return nil
	}
	return func(r *http.Request) string {
		if value := r.Header.Get(header); value != "" {
			return value
		}
		// The proxy did not set it. Use one shared bucket for all such
		// requests rather than trusting anything else in the request.
		return "unknown"
	}
}
