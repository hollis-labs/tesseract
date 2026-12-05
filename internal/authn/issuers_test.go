package authn

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	auth "github.com/hollis-labs/libs/security/auth"
	"github.com/hollis-labs/tesseract/internal/config"
)

const wardenTestIssuer = "https://warden.test"

// signer is a second issuer (Warden) with its own key.
type signer struct {
	t    *testing.T
	priv ed25519.PrivateKey
	jwks []byte
	kid  string
}

func newSigner(t *testing.T, kid string) *signer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "kid": kid, "use": "sig", "x": base64.RawURLEncoding.EncodeToString(pub),
	}}})
	return &signer{t: t, priv: priv, jwks: jwks, kid: kid}
}

func (s *signer) mint(iss, aud, sub, scope, jti string) string {
	c := map[string]any{"iss": iss, "sub": sub, "aud": aud, "scope": scope, "jti": jti, "kind": "agent",
		"exp": time.Now().Add(10 * time.Minute).Unix(), "iat": time.Now().Unix()}
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	in := enc(map[string]string{"alg": "EdDSA", "kid": s.kid, "typ": "JWT"}) + "." + enc(c)
	return in + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.priv, []byte(in)))
}

func (s *signer) bootstrapFile() string {
	p := filepath.Join(s.t.TempDir(), "warden.jwks.json")
	if err := os.WriteFile(p, s.jwks, 0o600); err != nil {
		s.t.Fatal(err)
	}
	return p
}

func wardenIssuer(w *signer) config.AuthIssuerConfig {
	return config.AuthIssuerConfig{Issuer: wardenTestIssuer, BootstrapKeyFile: w.bootstrapFile()}
}

func TestAdditionalIssuerAdmittedBesideThePrimary(t *testing.T) {
	f := newFixture(t)
	w := newSigner(t, "w1")
	s := f.serve(config.AuthConfig{Mode: "enforce", JWT: f.jwtConfig(),
		AdditionalIssuers: []config.AuthIssuerConfig{wardenIssuer(w)}}, nil)

	wantStatus(t, s.do("GET", "/v1/namespaces/list", f.jwt("tesseract.read", nil), nil), 200, "a Tether token still works")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", w.mint(wardenTestIssuer, "tesseract", "agent:agent-system/seat-1", "tesseract.read", "w-1"), nil), 200, "a Warden token is admitted")
	mtok := f.token("machine", defaultScopes, []string{"*"})
	wantStatus(t, s.do("GET", "/v1/namespaces/list", mtok, nil), 200, "a managed token still works")

	wantStatus(t, s.do("GET", "/v1/namespaces/list", w.mint(testIssuer, "tesseract", "x", "tesseract.read", "w-2"), nil), 401, "a Warden key cannot mint a Tether token")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", f.jwt("tesseract.read", map[string]any{"iss": wardenTestIssuer}), nil), 401, "a Tether key cannot mint a Warden token")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", w.mint(wardenTestIssuer, "torque", "x", "tesseract.read", "w-3"), nil), 401, "another audience")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", w.mint("https://other.test", "tesseract", "x", "tesseract.read", "w-4"), nil), 401, "an unknown issuer")

	// scopes and the namespace ceiling apply to Warden tokens as to Tether ones
	wantStatus(t, s.do("POST", "/v1/context/write", w.mint(wardenTestIssuer, "tesseract", "x", "tesseract.read", "w-5"), map[string]any{}), 403, "read-only Warden token cannot write")

	out := s.out.String()
	for _, want := range []string{
		`msg="auth admitted" issuer=tether-test sub=msg://agent/a1`,
		`msg="auth admitted" issuer=https://warden.test sub=agent:agent-system/seat-1`,
		`msg="auth admitted" issuer=managed-token sub=tesseract-token/`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("admit log missing %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "jwt/jwks[tether-test,https://warden.test]") {
		t.Fatalf("startup line should name both issuers:\n%s", out)
	}
}

func TestAdditionalIssuerSharesTheNamespaceCeiling(t *testing.T) {
	f := newFixture(t)
	w := newSigner(t, "w1")
	jc := f.jwtConfig()
	jc.NamespaceGlobs = []string{"app/allowed/*"}
	s := f.serve(config.AuthConfig{Mode: "enforce", JWT: jc, AdditionalIssuers: []config.AuthIssuerConfig{wardenIssuer(w)}}, nil)
	tok := w.mint(wardenTestIssuer, "tesseract", "agent:agent-system/seat-1", "tesseract.read", "w-1")
	rec := s.do("GET", "/v1/memory/current?namespace=app/other/memory/x&key=k", tok, nil)
	if rec.Code != 403 || errCode(t, rec) != "namespace_not_permitted" {
		t.Fatalf("namespace ceiling not applied to a Warden token: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdditionalIssuerJWKSAndDenyListOverHTTP(t *testing.T) {
	f := newFixture(t)
	w := newSigner(t, "w1")
	var denied atomic.Bool
	warden := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jwks.json":
			_, _ = rw.Write(w.jwks)
		case "/v1/denylist":
			doc := auth.DenyListDoc{}
			if denied.Load() {
				doc.JTI = []string{"w-revoked"}
			}
			_ = json.NewEncoder(rw).Encode(doc)
		default:
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(warden.Close)
	denied.Store(true)
	s := f.serve(config.AuthConfig{Mode: "enforce", JWT: f.jwtConfig(), AdditionalIssuers: []config.AuthIssuerConfig{{
		Issuer: wardenTestIssuer, JWKSURL: warden.URL + "/.well-known/jwks.json",
		DenyList: config.AuthDenyListConfig{URL: warden.URL + "/v1/denylist"},
	}}}, nil)
	fine := w.mint(wardenTestIssuer, "tesseract", "agent:agent-system/seat-1", "tesseract.read", "w-fine")
	revoked := w.mint(wardenTestIssuer, "tesseract", "agent:agent-system/seat-1", "tesseract.read", "w-revoked")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", fine, nil), 200, "Warden JWT verified via JWKS over HTTP")
	waitFor(t, func() bool { return s.do("GET", "/v1/namespaces/list", revoked, nil).Code == 401 }, "Warden revocation learned")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", f.jwt("tesseract.read", nil), nil), 200, "the Tether token is unaffected by Warden's deny-list")
}

func TestAdditionalIssuerReloadAddsAndRemovesIt(t *testing.T) {
	f := newFixture(t)
	w := newSigner(t, "w1")
	base := config.AuthConfig{Mode: "enforce", JWT: f.jwtConfig()}
	s := f.serve(base, nil)
	tok := w.mint(wardenTestIssuer, "tesseract", "agent:agent-system/seat-1", "tesseract.read", "w-1")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", tok, nil), 401, "before Warden is trusted")
	with := base
	with.AdditionalIssuers = []config.AuthIssuerConfig{wardenIssuer(w)}
	if err := s.rt.Reload(with); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s.do("GET", "/v1/namespaces/list", tok, nil), 200, "after adding Warden")
	wantStatus(t, s.do("GET", "/v1/namespaces/list", f.jwt("tesseract.read", nil), nil), 200, "Tether after adding Warden")
	if err := s.rt.Reload(base); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s.do("GET", "/v1/namespaces/list", tok, nil), 401, "after removing Warden")
}

func TestAdditionalIssuerConfigErrors(t *testing.T) {
	f := newFixture(t)
	w := newSigner(t, "w1")
	cases := map[string]config.AuthConfig{
		"no issuer":      {JWT: f.jwtConfig(), AdditionalIssuers: []config.AuthIssuerConfig{{BootstrapKeyFile: w.bootstrapFile()}}},
		"primary again":  {JWT: f.jwtConfig(), AdditionalIssuers: []config.AuthIssuerConfig{{Issuer: testIssuer, BootstrapKeyFile: w.bootstrapFile()}}},
		"listed twice":   {JWT: f.jwtConfig(), AdditionalIssuers: []config.AuthIssuerConfig{wardenIssuer(w), wardenIssuer(w)}},
		"no primary jwt": {AdditionalIssuers: []config.AuthIssuerConfig{wardenIssuer(w)}},
		"literal bearer": {JWT: f.jwtConfig(), AdditionalIssuers: []config.AuthIssuerConfig{{Issuer: wardenTestIssuer, BootstrapKeyFile: w.bootstrapFile(), DenyList: config.AuthDenyListConfig{URL: "http://127.0.0.1:1/x", BearerRef: "literal"}}}},
	}
	for name, cfg := range cases {
		cfg.Mode = "enforce"
		_, err := Build(t.Context(), Options{Config: cfg, Addr: "127.0.0.1:8089", Loopback: true, Store: f.store})
		if err == nil {
			t.Fatalf("%s: Build should fail", name)
		}
	}
}

func TestConfigLoadsAdditionalIssuers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(`auth:
  jwt:
    issuer: tether
    namespace_globs: [project/*]
  additional_issuers:
    - issuer: https://warden.nanite.cloud
      audience: tesseract
      jwks_url: https://warden.nanite.cloud/.well-known/jwks.json
      deny_list:
        url: https://warden.nanite.cloud/v1/denylist
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auth.AdditionalIssuers) != 1 || cfg.Auth.AdditionalIssuers[0].DenyList.URL != "https://warden.nanite.cloud/v1/denylist" ||
		cfg.Auth.AdditionalIssuers[0].Issuer != "https://warden.nanite.cloud" {
		t.Fatalf("additional_issuers not loaded: %+v", cfg.Auth.AdditionalIssuers)
	}
}
