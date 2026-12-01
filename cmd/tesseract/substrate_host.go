package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	paths "github.com/hollis-labs/libs/core/util/apppaths"
	libauth "github.com/hollis-labs/libs/security/auth"
	libpolicy "github.com/hollis-labs/libs/security/policy"
	"github.com/hollis-labs/substrate/boot"
	"github.com/hollis-labs/substrate/module"
	"github.com/hollis-labs/substrate/modules/auth"
	"github.com/hollis-labs/substrate/modules/cli"
	"github.com/hollis-labs/substrate/modules/health"
	"github.com/hollis-labs/substrate/modules/httphost"
	"github.com/hollis-labs/substrate/modules/identity"
	"github.com/hollis-labs/substrate/modules/mcp"
	"github.com/hollis-labs/substrate/modules/policy"
	"github.com/spf13/cobra"

	"github.com/hollis-labs/tesseract/internal/authscope"
	"github.com/hollis-labs/tesseract/internal/config"
	"github.com/hollis-labs/tesseract/internal/contextapi"
	"github.com/hollis-labs/tesseract/internal/contextpolicy"
	"github.com/hollis-labs/tesseract/internal/contextstore"
	"github.com/hollis-labs/tesseract/internal/credentials"
	"github.com/hollis-labs/tesseract/internal/event"
	"github.com/hollis-labs/tesseract/internal/knowledge"
	"github.com/hollis-labs/tesseract/internal/mcpadapter"
	"github.com/hollis-labs/tesseract/internal/promotion"
	"github.com/hollis-labs/tesseract/internal/workspace"
)

type hostSettings struct {
	Principals map[string][]string `json:"principals"`
}

func readHostSettings(app *module.App) (hostSettings, error) {
	var settings hostSettings
	raw, err := json.Marshal(app.Config["tesseract"])
	if err != nil {
		return settings, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&settings); err != nil {
		return settings, fmt.Errorf("tesseract settings: %w", err)
	}
	for id, globs := range settings.Principals {
		if strings.TrimSpace(id) == "" {
			return settings, errors.New("tesseract.principals: empty principal ID")
		}
		for _, glob := range globs {
			if _, err := path.Match(glob, ""); err != nil || strings.TrimSpace(glob) == "" {
				return settings, fmt.Errorf("tesseract.principals: invalid namespace glob %q", glob)
			}
		}
	}
	return settings, nil
}

func runSubstrate(ctx context.Context, args []string, stdout, stderr *os.File) int {
	if err := executeSubstrate(ctx, args, stdout, stderr); err != nil {
		_, _ = fmt.Fprintln(stderr, "tesseract:", err)
		return 1
	}
	return 0
}

func executeSubstrate(ctx context.Context, args []string, stdout, stderr *os.File) (err error) {
	var serveFlags *hostedHTTPOptions
	var tokenFile *string
	switch args[0] {
	case "serve":
		fs, opts := hostedServeFlags()
		if err := parseHostedFlags(fs, args[1:]); err != nil {
			return err
		}
		if opts.requestLogMode != "redacted" && opts.requestLogMode != "full" {
			return errors.New("request-log-mode must be redacted or full")
		}
		serveFlags = opts
	case "mcp":
		fs, file := hostedMCPFlags()
		if err := parseHostedFlags(fs, args[1:]); err != nil {
			return err
		}
		tokenFile = file
	case "migrate-from":
		return migrateFromCommand(ctx, args[1:], stdout, stderr)
	}
	layout, err := config.ResolveLayout()
	if err != nil {
		return err
	}

	var settings hostSettings
	policy.UsePDP(namespaceGrantPolicy{})
	run, err := boot.StartWith(ctx, substrateApp, substrateModules, substrateConfigJSON, boot.Options{
		AfterConfig: func(_ context.Context, app *module.App) error {
			s, err := readHostSettings(app)
			if err != nil {
				return err
			}
			settings = s
			// Keep identity and its migrations separate from the portable corpus.
			db, _ := app.Config["database"].(map[string]any)
			if db == nil {
				db = map[string]any{}
				app.Config["database"] = db
			}
			sqlite, _ := db["sqlite"].(map[string]any)
			if sqlite == nil {
				sqlite = map[string]any{}
				db["sqlite"] = sqlite
			}
			if sqlite["path"] == nil {
				sqlite["path"] = filepath.Join(layout.StateDir(), "identity.db")
			}
			id, _ := app.Config["identity"].(map[string]any)
			if id["key_file"] == nil {
				id["key_file"] = filepath.Join(layout.StateDir(), "identity-signing.key")
			}
			mcpConfig, _ := app.Config["mcp"].(map[string]any)
			if mcpConfig == nil {
				mcpConfig = map[string]any{}
				app.Config["mcp"] = mcpConfig
			}
			if mcpConfig["version"] == nil {
				mcpConfig["version"] = buildVersion()
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = errors.Join(err, run.Stop(stopCtx))
	}()

	app := run.App
	root := cli.Root(app)
	root.Short = "Tesseract on Substrate"
	root.SilenceErrors = true
	// Effective config can contain credentials supplied through the auth module.
	root.RemoveCommand(findSubstrateCommand(root, "config"))
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetArgs(args)
	authorizer := &hostAuthorizer{app: app, settings: settings}
	contextapi.RegisterRouteScopes(auth.ScopeTable(app))
	mcpadapter.RegisterToolScopes(auth.ScopeTable(app))
	if serveFlags != nil || tokenFile != nil {
		return runHostedTesseract(ctx, app, authorizer, layout, stdout, stderr, serveFlags, tokenFile)
	}
	return root.ExecuteContext(ctx)
}

func findSubstrateCommand(root *cobra.Command, name string) *cobra.Command {
	for _, cmd := range root.Commands() {
		if cmd.Name() == name {
			return cmd
		}
	}
	return nil
}

type hostedHTTPOptions struct {
	addr, requestLogMode string
	metrics, requestLogs bool
	grace                time.Duration
}

func hostedServeFlags() (*flag.FlagSet, *hostedHTTPOptions) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	opts := &hostedHTTPOptions{}
	fs.StringVar(&opts.addr, "addr", "", "override httphost.addr")
	fs.BoolVar(&opts.metrics, "metrics", false, "enable /v1/metrics")
	fs.BoolVar(&opts.requestLogs, "request-logs", false, "enable API request logs")
	fs.StringVar(&opts.requestLogMode, "request-log-mode", "redacted", "API request log mode: redacted or full")
	fs.DurationVar(&opts.grace, "shutdown-timeout", 0, "override graceful shutdown timeout")
	return fs, opts
}

func hostedMCPFlags() (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	return fs, fs.String("token-file", "", "Substrate bearer credential file (defaults to mcp.stdio_token_file)")
}

func parseHostedFlags(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s takes no positional arguments", fs.Name())
	}
	return nil
}

func runHostedTesseract(ctx context.Context, app *module.App, authorizer *hostAuthorizer, layout paths.Layout, stdout, stderr *os.File, serve *hostedHTTPOptions, tokenFile *string) error {
	configPath := filepath.Join(layout.ConfigDir(), "config.yaml")
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if err := loadTypeRegistry(filepath.Join(layout.ConfigDir(), "types.yaml")); err != nil {
		return err
	}
	store, err := contextstore.Open(ctx, contextstore.Config{
		RootDir: layout.DataDir(), RecordsDir: filepath.Join(layout.StateDir(), "records"), DBPath: layout.MainDB(),
	})
	if err != nil {
		return err
	}
	defer store.Close()

	if tokenFile != nil {
		moduleConfig, _ := app.Config["mcp"].(map[string]any)
		file := *tokenFile
		if file == "" {
			file, _ = moduleConfig["stdio_token_file"].(string)
		}
		if file != "" {
			if _, err := credentials.ReadTokenFile(file); err != nil {
				return fmt.Errorf("MCP credential file: %w", err)
			}
		}
		mem, err := setupChildMemorySubsystem(ctx, store, stderr, layout, cfg)
		if err != nil {
			return err
		}
		defer mem.Close()
		scope, _ := moduleConfig["scope"].(string)
		if scope == "" {
			scope = app.Name + ".mcp"
		}
		authorizer.stdioFile, authorizer.stdioScope = file, scope
		adapter := newMCPAdapter(store, "", mem, cfg, stderr)
		adapter.Auth = authorizer
		adapter.Attach(mcp.Server(app))
		return mcp.ServeStdio(ctx, app, mcp.StdioOptions{In: os.Stdin, Out: stdout, TokenFile: file, Notice: stderr})
	}

	mem, err := setupDaemonMemorySubsystem(ctx, store, stderr, layout, cfg)
	if err != nil {
		return err
	}
	defer mem.Close()
	adapter := newMCPAdapter(store, "", mem, cfg, stderr)
	adapter.Auth = authorizer
	adapter.Attach(mcp.Server(app))

	api := contextapi.NewServer(store, contextpolicy.New())
	api.EnableMetrics = serve.metrics
	api.EnableRequestLogging = serve.requestLogs
	api.RequestLogMode = serve.requestLogMode
	api.LogWriter = stderr
	api.Auth = authorizer
	api.DisableLegacyTokenAdministration = true
	api.MemoryStore = mem.Store
	api.KnowledgeStore = knowledge.New(mem.Store)
	api.EventStore = event.New(mem.Store)
	api.WorkspaceStore = workspace.NewStore(store.DB())
	api.WorkspacePromotionStore = promotion.NewStore(store, mem.Store)
	api.Layout = layout
	api.ConfigFile = configPath
	api.QueueDBPath = mem.QueueDBPath
	api.QueueDB = mem.queueDB
	api.RuntimeConfig = cfg
	retention, err := config.ParseWorkspaceRetention(cfg.Workspace.Retention)
	if err != nil {
		return err
	}
	if retention.AutomaticInterval > 0 {
		job := &workspace.RetentionJob{
			Store:     api.WorkspaceStore,
			Settings:  workspace.RetentionSettings{PurgeEnabled: retention.PurgeEnabled, MinimumIdle: retention.MinimumIdle},
			Interval:  retention.AutomaticInterval,
			BatchSize: retention.BatchSize,
		}
		mem.startWorker(job.Run)
	}
	if api.SynthesisProvider, err = createSynthesisProvider(cfg, stderr); err != nil {
		return err
	}
	if api.SynthesisProvider != nil {
		api.SynthesisConfig = cfg.Synthesis
		api.ModelsDev = createModelsDevClient(ctx, stderr)
	}
	health.From(app).Add("corpus", store.DB().PingContext)
	h, err := httphost.Handler(app, httphost.Options{Mounts: []httphost.Mount{
		// Tesseract's dispatcher owns public-route exceptions and its error
		// envelope. Its Authenticator delegates protected routes to the same guard.
		{Pattern: "/v1/", Handler: api, Open: true, Raw: true},
	}})
	if err != nil {
		return err
	}
	return httphost.Serve(ctx, app, identity.From(app).Middleware(h), httphost.ServeOptions{Addr: serve.addr, GracePeriod: serve.grace})
}

type hostAuthorizer struct {
	app      *module.App
	settings hostSettings

	// A stdio process can outlive its initial credential. Resolve the
	// current file once per call, then share the verified claims for that call.
	stdioFile  string
	stdioScope string
}

func (a *hostAuthorizer) Middleware(next http.Handler) http.Handler {
	return auth.Middleware(a.app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := libauth.FromContext(r.Context())
		if !p.Verified {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

func (a *hostAuthorizer) Status() string { return "auth=" + string(auth.Guard(a.app).Mode()) }

func (a *hostAuthorizer) ClaimsFor(ctx context.Context, p libauth.Principal) (contextstore.AuthToken, bool) {
	if !p.Verified {
		return contextstore.AuthToken{}, false
	}
	globs := a.namespaceGrants(ctx, p)
	if len(globs) == 0 {
		return contextstore.AuthToken{}, false
	}
	tokenID := p.TokenID
	if tokenID == "" {
		tokenID = p.ID
	}
	claims := contextstore.AuthToken{
		TokenID: tokenID, ClientID: p.ID, Label: p.Display,
		Scopes: authscope.ToLegacy(p.Scopes), NamespaceGlobs: globs,
	}
	if !p.ExpiresAt.IsZero() {
		claims.ExpiresAt = p.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return claims, true
}

type hostedClaimsKey struct{}

func (a *hostAuthorizer) Authorize(ctx context.Context, tool string) (context.Context, error) {
	if a.stdioFile != "" && auth.Guard(a.app).Mode() != libauth.ModeOff {
		raw, err := credentials.ReadTokenFile(a.stdioFile)
		if err != nil {
			return ctx, libauth.ErrUnauthenticated
		}
		p, err := auth.Verify(ctx, a.app, raw)
		if err != nil || !p.Verified {
			return ctx, libauth.ErrUnauthenticated
		}
		if auth.Guard(a.app).Mode() == libauth.ModeEnforce && !p.HasScope(a.stdioScope) {
			return ctx, fmt.Errorf("%w: %s", libauth.ErrForbidden, a.stdioScope)
		}
		ctx = libauth.WithPrincipal(ctx, p)
	}
	if err := mcp.Authorize(ctx, a.app, tool); err != nil {
		return ctx, err
	}
	p, _ := libauth.FromContext(ctx)
	claims, ok := a.ClaimsFor(ctx, p)
	if !ok {
		if !p.Verified {
			return ctx, libauth.ErrUnauthenticated
		}
		return ctx, fmt.Errorf("%w: no configured namespace ceiling", libauth.ErrForbidden)
	}
	return context.WithValue(ctx, hostedClaimsKey{}, claims), nil
}

func (a *hostAuthorizer) ClaimsFromContext(ctx context.Context) (contextstore.AuthToken, bool) {
	claims, ok := ctx.Value(hostedClaimsKey{}).(contextstore.AuthToken)
	return claims, ok
}

func (a *hostAuthorizer) WhoamiBody(ctx context.Context, p libauth.Principal, verified bool) any {
	claims, _ := a.ClaimsFor(ctx, p)
	return map[string]any{"auth": a.Status(), "mode": auth.Guard(a.app).Mode(), "mode_source": "substrate",
		"verified": verified && p.Verified, "principal": p.ID, "display": p.Display, "kind": p.Kind,
		"scopes": p.Scopes, "namespace_globs": claims.NamespaceGlobs}
}

func (a *hostAuthorizer) SummaryBody() any {
	return map[string]any{"auth": a.Status(), "mode": auth.Guard(a.app).Mode(), "source": "substrate", "callers": []any{}, "dropped": 0}
}

// namespaceGrantPolicy admits access to the configured ceiling for a verified
// principal. The existing namespace predicates apply that ceiling to concrete
// records and to retrieval selectors before payload access or reinforcement.
type namespaceGrantPolicy struct{}

func (namespaceGrantPolicy) Evaluate(_ context.Context, req libpolicy.Request) (libpolicy.Decision, error) {
	configured, _ := req.Context["configured"].(bool)
	if configured {
		return libpolicy.Decision{Effect: libpolicy.Allow, Reason: "namespace ceiling configured"}, nil
	}
	return libpolicy.Decision{Effect: libpolicy.Deny, Reason: "no configured namespace ceiling"}, nil
}

func (a *hostAuthorizer) namespaceGrants(ctx context.Context, p libauth.Principal) []string {
	kind := p.Kind
	if kind == "" {
		kind = "bearer"
	}
	result, err := policy.From(a.app).Evaluate(ctx, libpolicy.Request{
		Principal: libpolicy.Principal{URN: "urn:tesseract:principal:" + url.PathEscape(p.ID), Kind: kind},
		Action:    "resolve-namespace-ceiling",
		Resource:  libpolicy.Resource{Type: "namespace-grant", ID: "corpus"},
		Scope:     "tesseract",
		Context:   map[string]any{"configured": len(a.settings.Principals[p.ID]) > 0},
	})
	if err != nil || result.Admission != libpolicy.Allow {
		return nil
	}
	return a.settings.Principals[p.ID]
}
