package reader

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func signTestJWT(t *testing.T, header, claims map[string]any, signFn func([]byte) []byte) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	inp := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sig := signFn([]byte(inp))
	return inp + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestVerifyJWTAlgorithmsAndSecurity(t *testing.T) {
	now := time.Now().Unix()

	t.Run("HS256 valid and tampered", func(t *testing.T) {
		secret := "super-secret-hs256-key"
		tok := signTestJWT(t,
			map[string]any{"alg": "HS256", "typ": "JWT"},
			map[string]any{"sub": "usr_1", "iss": "test-iss", "aud": "typedock", "exp": now + 300},
			func(in []byte) []byte {
				m := hmac.New(sha256.New, []byte(secret))
				m.Write(in)
				return m.Sum(nil)
			},
		)
		res, err := VerifyJWT(context.Background(), tok, VerifyJWTOptions{
			Secret:   secret,
			Issuer:   "test-iss",
			Audience: "typedock",
		}, nil)
		if err != nil {
			t.Fatalf("VerifyJWT HS256 failed: %v", err)
		}
		if res.Claims["sub"] != "usr_1" {
			t.Fatalf("unexpected sub: %v", res.Claims["sub"])
		}

		// Tampered token must fail
		if _, err := VerifyJWT(context.Background(), tok+"x", VerifyJWTOptions{Secret: secret}, nil); err == nil {
			t.Fatal("expected tampered HS256 to fail")
		}
		// Expired token must fail
		expTok := signTestJWT(t,
			map[string]any{"alg": "HS256"},
			map[string]any{"sub": "usr_1", "exp": now - 600},
			func(in []byte) []byte {
				m := hmac.New(sha256.New, []byte(secret))
				m.Write(in)
				return m.Sum(nil)
			},
		)
		if _, err := VerifyJWT(context.Background(), expTok, VerifyJWTOptions{Secret: secret}, nil); err == nil {
			t.Fatal("expected expired HS256 to fail")
		}
	})

	t.Run("alg none rejected", func(t *testing.T) {
		tok := signTestJWT(t, map[string]any{"alg": "none"}, map[string]any{"sub": "evil"}, func([]byte) []byte { return nil })
		if _, err := VerifyJWT(context.Background(), tok, VerifyJWTOptions{Secret: "x"}, nil); err == nil {
			t.Fatal("alg:none must be rejected")
		}
	})

	t.Run("EdDSA PEM and key confusion blocked", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

		tok := signTestJWT(t,
			map[string]any{"alg": "EdDSA"},
			map[string]any{"sub": "ed_user", "scopes": []string{"plan:pro"}, "exp": now + 300},
			func(in []byte) []byte { return ed25519.Sign(priv, in) },
		)
		res, err := VerifyJWT(context.Background(), tok, VerifyJWTOptions{PublicKeyPEM: pemStr}, nil)
		if err != nil {
			t.Fatalf("EdDSA verify failed: %v", err)
		}
		if res.Claims["sub"] != "ed_user" {
			t.Fatalf("unexpected sub: %v", res.Claims["sub"])
		}

		// Key confusion: HS256 signed with PEM bytes must fail when PublicKeyPEM is set
		confused := signTestJWT(t, map[string]any{"alg": "HS256"}, map[string]any{"sub": "evil"}, func(in []byte) []byte {
			m := hmac.New(sha256.New, []byte(pemStr))
			m.Write(in)
			return m.Sum(nil)
		})
		if _, err := VerifyJWT(context.Background(), confused, VerifyJWTOptions{PublicKeyPEM: pemStr, Secret: pemStr}, nil); err == nil {
			t.Fatal("HS256/asymmetric key confusion must be rejected")
		}
	})

	t.Run("ES256 and RS256 via JWKS with kid cache & rotation", func(t *testing.T) {
		ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}

		var fetchCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetchCount.Add(1)
			xPad := make([]byte, 32)
			yPad := make([]byte, 32)
			ecPriv.X.FillBytes(xPad)
			ecPriv.Y.FillBytes(yPad)
			doc := jwkDocument{
				Keys: []jwkKey{
					{
						Kty: "EC", Kid: "ec-1", Use: "sig", Crv: "P-256",
						X: base64.RawURLEncoding.EncodeToString(xPad),
						Y: base64.RawURLEncoding.EncodeToString(yPad),
					},
					{
						Kty: "RSA", Kid: "rsa-1", Use: "sig",
						N: base64.RawURLEncoding.EncodeToString(rsaPriv.N.Bytes()),
						E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaPriv.E)).Bytes()),
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(doc)
		}))
		defer srv.Close()

		fetcher := NewJWKSFetcher(srv.Client())

		esTok := signTestJWT(t,
			map[string]any{"alg": "ES256", "kid": "ec-1"},
			map[string]any{"sub": "ec_usr", "exp": now + 300},
			func(in []byte) []byte {
				sum := sha256.Sum256(in)
				r, s, err := ecdsa.Sign(rand.Reader, ecPriv, sum[:])
				if err != nil {
					t.Fatal(err)
				}
				out := make([]byte, 64)
				r.FillBytes(out[:32])
				s.FillBytes(out[32:])
				return out
			},
		)
		rsTok := signTestJWT(t,
			map[string]any{"alg": "RS256", "kid": "rsa-1"},
			map[string]any{"sub": "rsa_usr", "exp": now + 300},
			func(in []byte) []byte {
				sum := sha256.Sum256(in)
				sig, err := rsa.SignPKCS1v15(rand.Reader, rsaPriv, crypto.SHA256, sum[:])
				if err != nil {
					t.Fatal(err)
				}
				return sig
			},
		)

		if _, err := VerifyJWT(context.Background(), esTok, VerifyJWTOptions{JWKSURL: srv.URL}, fetcher); err != nil {
			t.Fatalf("ES256 JWKS verify failed: %v", err)
		}
		if _, err := VerifyJWT(context.Background(), rsTok, VerifyJWTOptions{JWKSURL: srv.URL}, fetcher); err != nil {
			t.Fatalf("RS256 JWKS verify failed: %v", err)
		}
		if fetchCount.Load() != 1 {
			t.Fatalf("expected JWKS cached across 2 verifications, got %d fetches", fetchCount.Load())
		}
	})
}

func TestManifestScopeValidationAndFiltering(t *testing.T) {
	if err := ValidateManifestReaderScopes([]string{"lead:*", "plan:pro"}); err != nil {
		t.Fatalf("expected valid scopes, got %v", err)
	}
	for _, bad := range [][]string{
		{"*"},
		{"post:*"},
		{"post:abc"},
		{"lead*"},
		{""},
	} {
		if err := ValidateManifestReaderScopes(bad); err == nil {
			t.Fatalf("expected %v to be rejected", bad)
		}
	}

	allowed, dropped := FilterAllowedScopes(
		[]string{"lead:whitepaper-1", "plan:pro", "post:123"},
		[]string{"lead:*"},
	)
	if len(allowed) != 1 || allowed[0] != "lead:whitepaper-1" {
		t.Fatalf("unexpected allowed: %v", allowed)
	}
	if len(dropped) != 2 {
		t.Fatalf("expected 2 dropped scopes, got %v", dropped)
	}

	if !MatchAnyScope([]string{"plan:pro"}, []string{"plan:*"}) {
		t.Fatal("expected plan:* to match plan:pro")
	}
	if MatchAnyScope([]string{"lead:wp"}, []string{"plan:*"}) {
		t.Fatal("did not expect lead:wp to match plan:*")
	}
}

func TestReaderServiceUnlockPasscodeVersionFormAndEvents(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	posts := content.NewPostService(database)
	scopes := NewScopeService(database)
	passes := NewPassManager("test-session-secret")
	svc := NewService(scopes, passes, posts, nil)

	var events []map[string]any
	svc.EmitEvent = func(event string, payload map[string]any) {
		payload["_event"] = event
		events = append(events, payload)
	}

	// 1. Create a shared passcode scope and a form-linked scope
	newsletterScope, err := scopes.Create(ScopeInput{
		Name:       "メルマガ読者",
		Scope:      "pass:newsletter",
		UnlockType: UnlockTypePasscode,
		Passcode:   "alpha123",
	})
	if err != nil {
		t.Fatalf("create scope: %v", err)
	}
	_, err = scopes.Create(ScopeInput{
		Name:       "ホワイトペーパー読者",
		Scope:      "lead:whitepapers",
		UnlockType: UnlockTypeForm,
		FormSlug:   "wp-download",
	})
	if err != nil {
		t.Fatalf("create form scope: %v", err)
	}

	// 2. Create gated post requiring pass:newsletter OR lead:whitepapers OR per-post passcode
	body := `{"type":"doc","content":[
		{"type":"paragraph","content":[{"type":"text","text":"Teaser"}]},
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"scopes":["pass:newsletter","lead:whitepapers"],"passcode":"postonly99"}}},
		{"type":"paragraph","content":[{"type":"text","text":"ProtectedBody"}]}
	]}`
	p, err := posts.Create(content.PostInput{
		Title:  "Member Post",
		Slug:   "member-post",
		Body:   body,
		Status: "published",
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}
	gateParams, _ := content.ExtractReaderGateParams(p.Body)

	// 3. Unlock via shared scope passcode through POST /_reader/unlock
	mux := http.NewServeMux()
	svc.Register(mux)

	form := url.Values{
		"post_id":   {p.ID},
		"return_to": {"/posts/member-post"},
		"passcode":  {"alpha123"},
	}
	req := httptest.NewRequest(http.MethodPost, "/_reader/unlock", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.5:1234"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/posts/member-post" {
		t.Fatalf("expected 303 redirect to post, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	var passCookie, hintCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == PassCookieName {
			passCookie = c
		}
		if c.Name == HintCookieName {
			hintCookie = c
		}
	}
	if passCookie == nil || !passCookie.HttpOnly || hintCookie == nil || hintCookie.HttpOnly {
		t.Fatalf("unexpected cookies: pass=%+v hint=%+v", passCookie, hintCookie)
	}
	if len(events) != 1 || events[0]["_event"] != "reader.unlocked" {
		t.Fatalf("expected reader.unlocked event, got %+v", events)
	}

	// Verify /api/reader/me returns the scope and Cache-Control: private, no-store
	meReq := httptest.NewRequest(http.MethodGet, "/api/reader/me", nil)
	meReq.AddCookie(passCookie)
	meRec := httptest.NewRecorder()
	mux.ServeHTTP(meRec, meReq)
	if meRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("unexpected Cache-Control: %q", meRec.Header().Get("Cache-Control"))
	}
	var rc Context
	if err := json.Unmarshal(meRec.Body.Bytes(), &rc); err != nil {
		t.Fatal(err)
	}
	if !rc.Authenticated || len(rc.Scopes) != 1 || rc.Scopes[0] != "pass:newsletter" {
		t.Fatalf("unexpected /api/reader/me payload: %+v", rc)
	}

	// Verify EvaluateGate authorizes this cookie
	resolved, _ := svc.Resolve(nil, meReq)
	if !svc.EvaluateGate(p, gateParams, resolved).Authorized {
		t.Fatal("expected gate authorized with newsletter passcode cookie")
	}

	// 4. Rotate newsletter passcode -> old cookie must immediately stop authorizing
	if _, err := scopes.Update(newsletterScope.ID, ScopeInput{
		Name:       newsletterScope.Name,
		Scope:      newsletterScope.Scope,
		UnlockType: UnlockTypePasscode,
		Passcode:   "beta456",
	}); err != nil {
		t.Fatalf("update scope passcode: %v", err)
	}
	resolvedAfterRotate, _ := svc.Resolve(nil, meReq)
	if svc.EvaluateGate(p, gateParams, resolvedAfterRotate).Authorized {
		t.Fatal("expected old cookie invalidated immediately after passcode rotation")
	}

	// 5. Form submission auto-grants lead:whitepapers and merges onto existing cookie
	formRec := httptest.NewRecorder()
	formReq := httptest.NewRequest(http.MethodPost, "/plugins/form/submit", nil)
	formReq.AddCookie(passCookie)
	granted := svc.HandleFormSubmitted(formRec, formReq, "wp-download", "sub_99")
	if len(granted) != 1 || granted[0] != "lead:whitepapers" {
		t.Fatalf("expected lead:whitepapers granted, got %v", granted)
	}
	var mergedCookie *http.Cookie
	for _, c := range formRec.Result().Cookies() {
		if c.Name == PassCookieName {
			mergedCookie = c
		}
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/posts/member-post", nil)
	checkReq.AddCookie(mergedCookie)
	resolvedForm, _ := svc.Resolve(nil, checkReq)
	if !svc.EvaluateGate(p, gateParams, resolvedForm).Authorized {
		t.Fatal("expected gate authorized after form submission")
	}
}
