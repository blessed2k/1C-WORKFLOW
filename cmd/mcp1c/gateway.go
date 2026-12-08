package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway"
	"github.com/blessed2k/1C-WORKFLOW/internal/source"
	"github.com/blessed2k/1C-WORKFLOW/internal/syntax"
)

// gatewaySessionTimeout closes an MCP session nobody has used for this long. A
// client that comes back later gets 404 for the old session and starts a new
// one, as the transport prescribes.
const gatewaySessionTimeout = 2 * time.Hour

// gatewayServers hands every user of the gateway an MCP server of their own:
// the live tools of 1c-live over the gateway's base, every connector call
// carrying a short JWT signed for that user, so 1C answers with the user's own
// rights. A user's server is built on their first session and kept for the
// next ones; it holds no password, only the user name.
type gatewayServers struct {
	opts   options
	base   baseConfig
	signer *gateway.Signer
	// idx is the platform syntax index all users' servers share.
	idx *syntax.Index
	// journal, when set, records every tool call of every user.
	journal *gateway.Journal

	mu      sync.Mutex
	servers map[string]*mcp.Server
	closers []io.Closer
}

// newGatewayServers prepares the servers of base (name and URL of the connector
// in the JWT publication; user and password are ignored). opts carries the
// process tunables; what would let a call bypass the JWT is overridden: the
// base, the bases file and the credentials, the index (live data only) and the
// tools profile, which is core as in 1c-live (the write profile would build a
// server of its own on the bases file, with no JWT).
func newGatewayServers(opts options, base baseConfig, signer *gateway.Signer) *gatewayServers {
	base.User, base.Password = "", ""
	opts.baseURL = base.URL
	opts.basesFile = ""
	opts.user, opts.password = "", ""
	opts.projectsRoot = ""
	opts.toolsProfile = profileCore
	syntaxPath := opts.syntaxIndexPath()
	warnMissingSyntaxIndex(syntaxPath)
	return &gatewayServers{
		opts: opts, base: base, signer: signer, idx: syntax.NewLazy(syntaxPath),
		servers: make(map[string]*mcp.Server),
	}
}

// forUser returns the server of the 1C user named user, building it on first use.
func (g *gatewayServers) forUser(user string) *mcp.Server {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s, ok := g.servers[user]; ok {
		return s
	}
	server, closer := newServerWithLive(g.opts, func(options) *liveState { return g.liveState(user) }, g.idx)
	if g.journal != nil {
		server.AddReceivingMiddleware(journalTools(g.journal, user))
	}
	g.servers[user] = server
	g.closers = append(g.closers, closer)
	return server
}

// liveState is the one-base registry of user: the connector client signs every
// request for that user instead of sending a password.
func (g *gatewayServers) liveState(user string) *liveState {
	ls := newLiveState()
	ls.connect = func(b baseConfig) *source.HTTPSource {
		return source.NewHTTPSourceAuth(b.URL, g.signer.Authorize(user))
	}
	ls.add(g.base)
	_, _ = ls.setBase(g.base.Name) // the base was added the line above
	return ls
}

// serverFor is the getServer of the streamable handler: the user is the one of
// the token the bearer middleware verified. Without a user there is no server
// (the handler answers 400); the middleware lets no such request through, so
// this is a second lock, not the first.
func (g *gatewayServers) serverFor(r *http.Request) *mcp.Server {
	info := auth.TokenInfoFromContext(r.Context())
	if info == nil {
		return nil
	}
	user := strings.TrimSpace(info.UserID)
	if user == "" {
		return nil
	}
	return g.forUser(user)
}

// Close releases what the users' servers opened.
func (g *gatewayServers) Close() error {
	g.mu.Lock()
	closers := g.closers
	g.closers, g.servers = nil, make(map[string]*mcp.Server)
	g.mu.Unlock()
	var errs []error
	for _, c := range closers {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

// gatewayMCPHandler serves MCP over streamable HTTP to the users whose bearer
// token verify accepts. verify must fill TokenInfo.UserID with the 1C user
// name: the server is chosen by it, and the transport refuses a session to any
// other user than the one who opened it.
func gatewayMCPHandler(g *gatewayServers, verify auth.TokenVerifier, bearer *auth.RequireBearerTokenOptions) http.Handler {
	h := mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{SessionTimeout: gatewaySessionTimeout})
	return auth.RequireBearerToken(verify, bearer)(h)
}
