package observability

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func signTestHS256(t *testing.T, secret string, hdr map[string]any, claims map[string]any) string {
	t.Helper()
	hb, _ := json.Marshal(hdr)
	cb, _ := json.Marshal(claims)
	hEnc := base64.RawURLEncoding.EncodeToString(hb)
	cEnc := base64.RawURLEncoding.EncodeToString(cb)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(hEnc + "." + cEnc))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return hEnc + "." + cEnc + "." + sig
}

func TestAuthenticateHTTPRequest_FailClosedAndJWTVerification(t *testing.T) {
	const (
		secret  = "forecast-super-secret-32bytes-key!"
		tenantA = "11111111-1111-4111-8111-111111111111"
		tenantB = "22222222-2222-4222-8222-222222222222"
	)

	t.Setenv("APP_ENV", "prod")
	t.Setenv("JWT_SECRET", secret)
	t.Setenv("JWT_ISSUER", "pfm-auth")
	t.Setenv("JWT_AUDIENCE", "pfm-forecast")

	// Missing Authorization fails closed
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set(TenantIDHeader, tenantA)
	if _, err := AuthenticateHTTPRequest(req); err == nil {
		t.Fatal("expected error without Authorization in prod")
	}

	// Non-Bearer and empty Bearer rejected
	reqBad := httptest.NewRequest(http.MethodPost, "/", nil)
	reqBad.Header.Set("Authorization", "Basic abc")
	if _, err := AuthenticateHTTPRequest(reqBad); err == nil {
		t.Fatal("expected error for Basic auth")
	}
	reqEmpty := httptest.NewRequest(http.MethodPost, "/", nil)
	reqEmpty.Header.Set("Authorization", "Bearer   ")
	if _, err := AuthenticateHTTPRequest(reqEmpty); err == nil {
		t.Fatal("expected error for empty bearer")
	}

	// Valid HS256 JWT (string aud + array aud)
	validTok := signTestHS256(t, secret, map[string]any{"alg": "HS256"}, map[string]any{
		"sub":       tenantA,
		"tenant_id": tenantA,
		"iss":       "pfm-auth",
		"aud":       "pfm-forecast",
		"exp":       time.Now().Add(time.Hour).Unix(),
		"nbf":       time.Now().Add(-time.Minute).Unix(),
	})
	reqOK := httptest.NewRequest(http.MethodPost, "/", nil)
	reqOK.Header.Set("Authorization", "Bearer "+validTok)
	reqOK.Header.Set(TenantIDHeader, tenantA)
	got, err := AuthenticateHTTPRequest(reqOK)
	if err != nil || got != tenantA {
		t.Fatalf("expected valid tenant %s, got %q err=%v", tenantA, got, err)
	}

	// Array audience match
	arrAudTok := signTestHS256(t, secret, map[string]any{"alg": "HS256"}, map[string]any{
		"tenant_id": tenantA,
		"iss":       "pfm-auth",
		"aud":       []string{"other", "pfm-forecast"},
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	reqArr := httptest.NewRequest(http.MethodPost, "/", nil)
	reqArr.Header.Set("Authorization", "Bearer "+arrAudTok)
	if _, err := AuthenticateHTTPRequest(reqArr); err != nil {
		t.Fatalf("expected array aud match, got %v", err)
	}

	// Cross-tenant X-Tenant-ID mismatch -> ErrForbiddenTenant
	reqCross := httptest.NewRequest(http.MethodPost, "/", nil)
	reqCross.Header.Set("Authorization", "Bearer "+validTok)
	reqCross.Header.Set(TenantIDHeader, tenantB)
	if _, err := AuthenticateHTTPRequest(reqCross); err != ErrForbiddenTenant {
		t.Fatalf("expected ErrForbiddenTenant, got %v", err)
	}

	// Expired, future nbf, wrong iss, wrong aud, alg=none, tampered sig, malformed
	badCases := []string{
		"not-a-jwt",
		signTestHS256(t, secret, map[string]any{"alg": "none"}, map[string]any{"tenant_id": tenantA, "exp": time.Now().Add(time.Hour).Unix()}),
		signTestHS256(t, "wrong-secret", map[string]any{"alg": "HS256"}, map[string]any{"tenant_id": tenantA, "exp": time.Now().Add(time.Hour).Unix()}),
		signTestHS256(t, secret, map[string]any{"alg": "HS256"}, map[string]any{"tenant_id": tenantA, "iss": "pfm-auth", "aud": "pfm-forecast", "exp": time.Now().Add(-time.Hour).Unix()}),
		signTestHS256(t, secret, map[string]any{"alg": "HS256"}, map[string]any{"tenant_id": tenantA, "iss": "pfm-auth", "aud": "pfm-forecast", "exp": time.Now().Add(time.Hour).Unix(), "nbf": time.Now().Add(10 * time.Minute).Unix()}),
		signTestHS256(t, secret, map[string]any{"alg": "HS256"}, map[string]any{"tenant_id": tenantA, "iss": "wrong-iss", "aud": "pfm-forecast", "exp": time.Now().Add(time.Hour).Unix()}),
		signTestHS256(t, secret, map[string]any{"alg": "HS256"}, map[string]any{"tenant_id": tenantA, "iss": "pfm-auth", "aud": "wrong-aud", "exp": time.Now().Add(time.Hour).Unix()}),
		signTestHS256(t, secret, map[string]any{"alg": "HS256"}, map[string]any{"tenant_id": "bad-uuid", "iss": "pfm-auth", "aud": "pfm-forecast", "exp": time.Now().Add(time.Hour).Unix()}),
	}
	for i, tok := range badCases {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		if _, err := AuthenticateHTTPRequest(r); err == nil {
			t.Fatalf("case %d: expected auth failure", i)
		}
	}

	// Internal East-West service token match
	t.Setenv("EAST_WEST_SERVICE_TOKEN", "svc-east-west-secret")
	reqSvc := httptest.NewRequest(http.MethodPost, "/", nil)
	reqSvc.Header.Set("Authorization", "Bearer svc-east-west-secret")
	reqSvc.Header.Set(TenantIDHeader, tenantA)
	gotSvc, err := AuthenticateHTTPRequest(reqSvc)
	if err != nil || gotSvc != tenantA {
		t.Fatalf("expected service token auth success, got %q err=%v", gotSvc, err)
	}

	// Missing secret fails closed
	t.Setenv("JWT_SECRET", "")
	t.Setenv("PFM_INTERNAL_JWT_SECRET", "")
	reqNoSec := httptest.NewRequest(http.MethodPost, "/", nil)
	reqNoSec.Header.Set("Authorization", "Bearer "+validTok)
	if _, err := AuthenticateHTTPRequest(reqNoSec); err == nil {
		t.Fatal("expected error when JWT secret is not configured")
	}
}
