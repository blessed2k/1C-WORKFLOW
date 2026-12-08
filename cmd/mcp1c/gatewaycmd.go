package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway"
	"github.com/blessed2k/1C-WORKFLOW/internal/source"
)

// gatewayMCPPath is where the gateway serves MCP.
const gatewayMCPPath = "/mcp"

// gatewayDefaultListen is the address of the gateway unless told otherwise:
// the loopback only, stage 1 of TL-000476.
const gatewayDefaultListen = "127.0.0.1:8787"

// gatewayConfig is what mcp1c gateway runs with.
type gatewayConfig struct {
	listen    string // host:port to listen on
	publicURL string // base URL clients see; the MCP endpoint is publicURL + /mcp
	base      string // connector URL in the publication with JWT authentication
	baseName  string // name of the base in list_bases and answers
	loginBase string // connector URL where the password is checked with Basic auth
	keyFile   string // keyInformation string of default.vrd
	issuer    string
	audience  string
	lifetime  time.Duration // of a JWT for 1C
	allowFile string        // 1C user names allowed in, one per line
	journal   string        // JSON lines of sign-ins and tool calls
	// redirectURIs are the https return addresses a client may have; empty
	// leaves the default of the authorization server.
	redirectURIs []string
	opts         options // process tunables (query timeout, syntax index)
}

// gatewayStateDir is the per-user directory of the gateway files.
func gatewayStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mcp1c-gateway"
	}
	return filepath.Join(home, ".mcp1c-gateway")
}

// parseGatewayFlags reads the flags of mcp1c gateway.
func parseGatewayFlags(args []string, stderr io.Writer) (gatewayConfig, error) {
	var c gatewayConfig
	dir := gatewayStateDir()
	fs := flag.NewFlagSet("mcp1c gateway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.listen, "listen", gatewayDefaultListen, "address to listen on (host:port)")
	fs.StringVar(&c.publicURL, "public-url", "", "base URL clients reach the gateway at (default: http://<listen>)")
	fs.StringVar(&c.base, "base", envOr("MCP_1C_GATEWAY_BASE", ""), "connector URL in the 1C publication with JWT authentication (…/hs/mcp-1c)")
	fs.StringVar(&c.baseName, "base-name", "1С", "name of the base shown to the user")
	fs.StringVar(&c.loginBase, "login-base", "", "connector URL where the password is checked with Basic auth (default: -base)")
	fs.StringVar(&c.keyFile, "jwt-key", filepath.Join(dir, "jwt-hs256.key"), "file with the keyInformation string of default.vrd")
	fs.StringVar(&c.issuer, "jwt-issuer", gateway.DefaultIssuer, "issuer name of default.vrd")
	fs.StringVar(&c.audience, "jwt-audience", gateway.DefaultAudience, "accessTokenRecepientName of default.vrd")
	minutes := fs.Int("jwt-minutes", int(gateway.DefaultJWTLifetime/time.Minute), "lifetime of a JWT for 1C, minutes")
	fs.StringVar(&c.allowFile, "allow", filepath.Join(dir, "allow.txt"), "file of 1C user names allowed to sign in, one per line")
	fs.StringVar(&c.journal, "journal", filepath.Join(dir, "journal.jsonl"), "journal of sign-ins and tool calls (JSON lines)")
	redirects := fs.String("redirect-uris", gateway.DefaultRedirectURI, "https return addresses a client may have, comma-separated (the loopback is admitted besides)")
	registerLiveFlags(fs, &c.opts)
	registerSyntaxIndexFlag(fs, &c.opts)
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if strings.TrimSpace(c.base) == "" {
		return c, errors.New("не задан -base: URL коннектора в публикации 1С с входом по JWT")
	}
	if *minutes <= 0 {
		return c, errors.New("-jwt-minutes: срок JWT в минутах должен быть больше нуля")
	}
	c.lifetime = time.Duration(*minutes) * time.Minute
	for _, raw := range strings.Split(*redirects, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err != nil || u.Scheme != "https" || u.Host == "" || u.Fragment != "" {
			return c, fmt.Errorf("-redirect-uris: %q не адрес https", raw)
		}
		c.redirectURIs = append(c.redirectURIs, raw)
	}
	if len(c.redirectURIs) == 0 {
		return c, errors.New("-redirect-uris: не задан ни один адрес возврата")
	}
	if c.loginBase == "" {
		c.loginBase = c.base
	}
	if c.publicURL == "" {
		c.publicURL = "http://" + c.listen
	}
	c.publicURL = strings.TrimRight(c.publicURL, "/")
	if err := checkGatewayExposure(c.listen, c.publicURL); err != nil {
		return c, err
	}
	return c, nil
}

// checkGatewayExposure keeps the gateway on the loopback: it serves plain
// HTTP, and passwords and tokens do not cross the network without TLS. Stage 1
// of TL-000476 runs on one machine; an https public URL means a TLS front on
// that machine.
func checkGatewayExposure(listen, publicURL string) error {
	u, err := url.Parse(publicURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("-public-url %q не адрес http или https", publicURL)
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("-listen %q: %v", listen, err)
	}
	if !gateway.IsLoopbackHost(host) || (u.Scheme == "http" && !gateway.IsLoopbackHost(u.Hostname())) {
		return errors.New("шлюз слушает только localhost: пароли и токены по сети без TLS не передаются")
	}
	return nil
}

// buildGateway assembles the gateway: the MCP endpoint behind the token check
// and the authorization server around it. What the operator should know (the
// size of the allowlist, plain HTTP to 1C, failed sign-ins) goes to console.
func buildGateway(c gatewayConfig, console io.Writer) (http.Handler, io.Closer, error) {
	key, err := gateway.LoadKeyFile(c.keyFile)
	if errors.Is(err, fs.ErrNotExist) {
		err = fmt.Errorf("нет файла ключа %s: положите в него строку keyInformation из default.vrd публикации с JWT или укажите файл флагом -jwt-key", c.keyFile)
	}
	if err != nil {
		return nil, nil, err
	}
	signer, err := gateway.NewSigner(key, c.issuer, c.audience, c.lifetime)
	if err != nil {
		return nil, nil, err
	}
	allow, err := gateway.NewAllowlist(c.allowFile)
	if errors.Is(err, fs.ErrNotExist) {
		err = fmt.Errorf("нет списка допуска %s: создайте его в UTF-8, по имени пользователя 1С в строке, или укажите файл флагом -allow", c.allowFile)
	}
	if err != nil {
		return nil, nil, err
	}
	journal, journalFile, err := gateway.OpenJournal(c.journal)
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(console, "mcp1c gateway: в списке допуска имён: %d (%s)\n", allow.Len(), c.allowFile)
	for _, u := range []struct{ url, what string }{{c.loginBase, "пароль"}, {c.base, "JWT"}} {
		if p, err := url.Parse(u.url); err == nil && p.Scheme == "http" && !gateway.IsLoopbackHost(p.Hostname()) {
			fmt.Fprintf(console, "mcp1c gateway: внимание: %s идёт по http без TLS, %s виден в сети\n", u.url, u.what)
		}
	}
	servers := newGatewayServers(c.opts, baseConfig{Name: c.baseName, URL: c.base}, signer)
	servers.journal = journal

	resource := c.publicURL + gatewayMCPPath
	as := gateway.NewAuthServer(c.publicURL, resource, key, allow, gatewayLoginCheck(c.loginBase, c.base, signer, console), journal)
	if len(c.redirectURIs) > 0 {
		as.RedirectURIs = c.redirectURIs
	}
	mux := http.NewServeMux()
	as.Register(mux)
	mux.Handle(gatewayMCPPath, gatewayMCPHandler(servers, as.Verify,
		&auth.RequireBearerTokenOptions{ResourceMetadataURL: as.ResourceMetadataURL()}))
	return mux, closeAll{servers, journalFile}, nil
}

type closeAll []io.Closer

func (c closeAll) Close() error {
	var errs []error
	for _, x := range c {
		errs = append(errs, x.Close())
	}
	return errors.Join(errs...)
}

// gatewayLoginCheck checks a sign-in: the password with one Basic call of
// /configuration on loginBase, then that 1C accepts the JWT of the user on
// base, so that a user without token authentication learns it at the sign-in
// and not at the first tool call. The password is used for that one call.
// Errors other than the user's own (1C down, a wrong key, a wrong address) go
// to the journal and to console with the address of 1C, where the operator
// sees them; the user is told that 1C does not answer.
func gatewayLoginCheck(loginBase, base string, signer *gateway.Signer, console io.Writer) gateway.CheckLogin {
	return func(ctx context.Context, user, password string) error {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		fault := func(err error) error {
			fmt.Fprintf(console, "mcp1c gateway: вход «%s» не прошёл: %v\n", user, err)
			return err
		}
		if _, err := source.NewHTTPSource(loginBase, user, password).ConfigurationInfo(ctx); err != nil {
			var ce *source.ConnectorError
			switch {
			case errors.As(err, &ce) && ce.Status == http.StatusUnauthorized:
				return gateway.ErrBadCredentials
			case errors.As(err, &ce) && ce.Status == http.StatusForbidden:
				return fmt.Errorf("%w: у пользователя нет права на коннектор MCP (роль MCP_ИспользованиеКоннектора), попросите администратора 1С выдать профиль с этой ролью", gateway.ErrNoAccess)
			}
			return fault(fmt.Errorf("1С не ответила на проверку пароля (%s): %v", loginBase, err))
		}
		if _, err := source.NewHTTPSourceAuth(base, signer.Authorize(user)).ConfigurationInfo(ctx); err != nil {
			var ce *source.ConnectorError
			if errors.As(err, &ce) && strings.Contains(ce.Message, "Идентификация пользователя") {
				return fmt.Errorf("%w: в 1С у пользователя не включена аутентификация токеном доступа, попросите администратора 1С её включить", gateway.ErrNoAccess)
			}
			return fault(fmt.Errorf("1С не приняла JWT шлюза (%s): %v", base, err))
		}
		return nil
	}
}

// probeConnector looks whether a connector URL answers at all, without
// credentials: a publication that asks for them (401) is alive. It returns a
// warning for the console, "" when all is well.
func probeConnector(ctx context.Context, base string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/configuration", nil)
	if err != nil {
		return fmt.Sprintf("%s: %v", base, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Sprintf("%s не отвечает (%v): вход не пройдёт, пока 1С не ответит", base, err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusOK:
		return ""
	case http.StatusNotFound:
		return fmt.Sprintf("%s: 404, коннектора MCP по этому адресу нет", base)
	}
	return fmt.Sprintf("%s ответил %d на запрос без входа, ожидался 401", base, resp.StatusCode)
}

// journalTools records every tool call of user in the journal: tool, its
// arguments (the query text among them) and whether it failed.
func journalTools(journal *gateway.Journal, user string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			call, ok := req.(*mcp.CallToolRequest)
			if method != "tools/call" || !ok || call.Params == nil {
				return res, err
			}
			detail := "ok"
			if r, isResult := res.(*mcp.CallToolResult); err != nil || (isResult && r != nil && r.IsError) {
				detail = "error"
			}
			journal.Write(gateway.Entry{Event: gateway.EventToolCall, User: user, Tool: call.Params.Name, Args: call.Params.Arguments, Detail: detail})
			return res, err
		}
	}
}

// runGateway is mcp1c gateway: it serves until interrupted.
func runGateway(args []string, stderr io.Writer) int {
	c, err := parseGatewayFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "mcp1c gateway: %v\n", err)
		return 2
	}
	handler, closer, err := buildGateway(c, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "mcp1c gateway: %v\n", err)
		return 1
	}
	defer closer.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	for _, base := range slices.Compact([]string{c.base, c.loginBase}) {
		if warn := probeConnector(ctx, base); warn != "" {
			fmt.Fprintf(stderr, "mcp1c gateway: внимание: %s\n", warn)
		}
	}
	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		fmt.Fprintf(stderr, "mcp1c gateway: адрес %s занят или недоступен: %v\n", c.listen, err)
		return 1
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	fmt.Fprintf(stderr, "mcp1c gateway: MCP на %s%s, база %s (%s)\n", c.publicURL, gatewayMCPPath, c.baseName, c.base)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "mcp1c gateway: %v\n", err)
		return 1
	}
	return 0
}
