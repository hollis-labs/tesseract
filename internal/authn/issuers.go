package authn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	auth "github.com/hollis-labs/libs/security/auth"
	"github.com/hollis-labs/tesseract/internal/config"
	"github.com/hollis-labs/tesseract/internal/credentials"
)

// Additional JWT issuers (Warden beside Tether).
//
// auth.jwt is the primary issuer; auth.additional_issuers lists more. Every
// issuer has its own JWT verifier, JWKS refresh loop and (optional) deny-list.
// A JWT is routed to the verifier whose issuer equals its unverified "iss"
// claim; anything else goes to the primary verifier, which checks iss itself.
// So a token of one issuer never makes another issuer refetch its JWKS. All
// issuers share auth.jwt.namespace_globs and the canonical tesseract.* scope
// names (authscope.ToLegacy). Each admission is logged with the issuer that
// admitted it (admitLog), so the remaining callers of an issuer being retired
// can be read off the log.

// buildIssuer builds one issuer's verifier under ctx (the generation's
// lifetime: fail cancels it, so loops started here stop with it). where names
// the config section in errors. Deny-lists are kept per URL in st.denies; the
// previous generation's list for an unchanged URL is carried over, so a reload
// never forgets a revocation, and a URL not heard from before needs a
// validated first poll on a reload.
func (rt *Runtime) buildIssuer(ctx context.Context, prev *runtimeState, st *runtimeState, where string, ic config.AuthIssuerConfig) (auth.Verifier, error) {
	o := rt.opts
	denyURL := strings.TrimSpace(ic.DenyList.URL)
	jcfg := auth.JWTConfig{
		Issuer:           strings.TrimSpace(ic.Issuer),
		Audience:         firstNonEmpty(strings.TrimSpace(ic.Audience), DefaultAudience),
		JWKSURL:          strings.TrimSpace(ic.JWKSURL),
		BootstrapKeyFile: strings.TrimSpace(ic.BootstrapKeyFile),
	}
	sect := where + ".jwt"
	denySect := where + ".deny_list"
	if where != "auth" {
		sect, denySect = where, where+".deny_list"
	}
	if jcfg.JWKSURL == "" && jcfg.BootstrapKeyFile == "" && where != "auth" && jcfg.Issuer != "" {
		jcfg.JWKSURL = strings.TrimRight(jcfg.Issuer, "/") + "/.well-known/jwks.json"
	}
	var poller *auth.DenyListPoller
	if denyURL != "" {
		dl, reused := st.denies[denyURL]
		if !reused && prev != nil {
			dl, reused = prev.denies[denyURL]
		}
		if !reused || dl == nil {
			dl, reused = auth.NewDenyList(), false
		}
		_, already := st.denies[denyURL]
		st.denies[denyURL] = dl
		jcfg.DenyList = dl
		if !already { // one poller per URL per generation
			poller = &auth.DenyListPoller{URL: denyURL, List: dl, Logger: slog.New(slog.NewTextHandler(discardIfNil(o.Stderr), &slog.HandlerOptions{Level: slog.LevelWarn}))}
			if ref := strings.TrimSpace(ic.DenyList.BearerRef); ref != "" {
				if !credentials.IsRef(ref) {
					return nil, fmt.Errorf("%s.bearer_ref must be a go-secrets reference (file://, op://, keychain://, helper://), not a literal", denySect)
				}
				bearer, err := credentials.Resolve(ctx, o.Resolver, ref)
				if err != nil {
					return nil, fmt.Errorf("%s.bearer_ref: %w", denySect, err)
				}
				poller.Header = http.Header{"Authorization": []string{"Bearer " + bearer}}
			}
			if prev != nil && !reused {
				// A deny-list endpoint we have not heard from: there is no known
				// state to keep, so require a validated first fetch before this
				// generation is published. The running one is kept on failure.
				pctx, pcancel := context.WithTimeout(ctx, reloadFetchTimeout)
				perr := poller.Poll(pctx)
				pcancel()
				if perr != nil {
					return nil, fmt.Errorf("%s: first fetch from the new endpoint failed (the running configuration is kept): %s", denySect, scrubTransport(perr))
				}
			}
		}
	}
	v, err := auth.NewJWTVerifier(jcfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sect, err)
	}
	if prev != nil && jcfg.JWKSURL != "" && jcfg.BootstrapKeyFile == "" {
		// A reload must not swap in a verifier that cannot verify yet: fetch
		// the key set first, and keep the running generation if it fails.
		rctx, rcancel := context.WithTimeout(ctx, reloadFetchTimeout)
		rerr := v.Refresh(rctx)
		rcancel()
		if rerr != nil {
			return nil, fmt.Errorf("%s: first JWKS fetch failed (the running configuration is kept): %s", sect, scrubTransport(rerr))
		}
	}
	if poller != nil {
		st.denyOn = true
		go poller.Run(ctx)
	}
	go v.Run(ctx)
	return admitting{name: firstNonEmpty(jcfg.Issuer, "bootstrap-key"), log: rt.admits, v: v}, nil
}

// byIssuer routes a JWT to the verifier of its issuer.
type byIssuer struct {
	primary auth.Verifier
	extra   map[string]auth.Verifier // by iss
}

func (b byIssuer) Verify(ctx context.Context, token string) (auth.Principal, error) {
	if v, ok := b.extra[peekIssuer(token)]; ok {
		return v.Verify(ctx, token)
	}
	return b.primary.Verify(ctx, token)
}

// peekIssuer is the "iss" claim of a JWT, unverified (it only picks the
// verifier that checks it), or "" when token is not a JWT.
func peekIssuer(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(parts[1]) > 16<<10 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var c struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(b, &c) != nil {
		return ""
	}
	return c.Iss
}

// admitting records which issuer (or opaque credential kind) admitted a caller.
type admitting struct {
	name string
	log  *admitLog
	v    auth.Verifier
}

func (w admitting) Verify(ctx context.Context, token string) (auth.Principal, error) {
	p, err := w.v.Verify(ctx, token)
	if err == nil {
		w.log.admitted(w.name, p)
	}
	return p, err
}

// admitInfoEvery is how often the same (issuer, sub, kind) admission is
// repeated at INFO; every admission is logged at DEBUG.
const admitInfoEvery = 10 * time.Minute

// admitLog writes "auth admitted" lines (issuer, sub, kind, sid, parent,
// display) to the runtime's stderr, at INFO the first time per issuer+sub+kind
// in admitInfoEvery and at DEBUG otherwise. It is shared across reloads.
type admitLog struct {
	log  *slog.Logger
	now  func() time.Time
	mu   sync.Mutex
	last map[string]time.Time
}

func newAdmitLog(w io.Writer) *admitLog {
	return &admitLog{log: slog.New(slog.NewTextHandler(discardIfNil(w), nil)), now: time.Now, last: map[string]time.Time{}}
}

func (l *admitLog) admitted(issuer string, p auth.Principal) {
	if l == nil {
		return
	}
	attrs := []any{"issuer", issuer, "sub", p.ID, "kind", p.Kind, "sid", p.SessionID, "parent", p.Parent, "display", p.Display}
	key := issuer + "\x00" + p.ID + "\x00" + p.Kind
	now := l.now()
	l.mu.Lock()
	t, seen := l.last[key]
	info := !seen || now.Sub(t) >= admitInfoEvery
	if info {
		if len(l.last) >= 10000 {
			l.last = map[string]time.Time{} // bounded: forget and re-announce
		}
		l.last[key] = now
	}
	l.mu.Unlock()
	if info {
		l.log.Info("auth admitted", attrs...)
		return
	}
	l.log.Debug("auth admitted", attrs...)
}

// syncWriter serializes writes to the runtime stderr.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
