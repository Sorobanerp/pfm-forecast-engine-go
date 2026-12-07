package observability

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

var (
	ErrUnauthenticated = errors.New("missing or invalid authentication credentials")
	ErrForbiddenTenant = errors.New("authenticated tenant does not match requested X-Tenant-ID")
)

// IsLocalDevEnv returns true ONLY when APP_ENV is explicitly "local" or "development".
func IsLocalDevEnv() bool {
	env := strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV")))
	return env == "local" || env == "development"
}

type jwtHeader struct {
	Alg string `json:"alg"`
}

type jwtClaims struct {
	Sub      string `json:"sub"`
	TenantID string `json:"tenant_id"`
	Role     string `json:"role"`
	Iss      string `json:"iss"`
	Aud      any    `json:"aud"`
	Exp      int64  `json:"exp"`
	Nbf      int64  `json:"nbf"`
}

// AuthenticateHTTPRequest enforces fail-closed Bearer JWT / service-token verification outside
// explicit local/development mode and derives/validates tenant_id against verified claims.
func AuthenticateHTTPRequest(r *http.Request) (string, error) {
	headerTenant := strings.TrimSpace(r.Header.Get(TenantIDHeader))
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if authHeader == "" {
		if IsLocalDevEnv() && headerTenant != "" {
			return ValidateTenantUUID(headerTenant)
		}
		return "", ErrUnauthenticated
	}
	if !strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
		return "", ErrUnauthenticated
	}
	rawToken := strings.TrimSpace(authHeader[7:])
	if rawToken == "" {
		return "", ErrUnauthenticated
	}

	// Internal East-West service token match (constant-time)
	for _, envKey := range []string{"EAST_WEST_SERVICE_TOKEN", "INTERNAL_SERVICE_TOKEN"} {
		if svcTok := strings.TrimSpace(os.Getenv(envKey)); svcTok != "" {
			if subtle.ConstantTimeCompare([]byte(svcTok), []byte(rawToken)) == 1 {
				return ValidateTenantUUID(headerTenant)
			}
		}
	}

	// Cryptographic HS256 JWT verification (signature, alg, exp, nbf, iss, aud)
	claims, err := verifyHS256JWT(rawToken)
	if err != nil {
		return "", err
	}
	verifiedTenant, err := ValidateTenantUUID(claims.TenantID)
	if err != nil {
		return "", ErrUnauthenticated
	}
	if headerTenant != "" && !strings.EqualFold(verifiedTenant, headerTenant) {
		return "", ErrForbiddenTenant
	}
	return verifiedTenant, nil
}

func verifyHS256JWT(token string) (*jwtClaims, error) {
	secret := strings.TrimSpace(os.Getenv("PFM_INTERNAL_JWT_SECRET"))
	if secret == "" {
		secret = strings.TrimSpace(os.Getenv("JWT_SECRET"))
	}
	if secret == "" {
		return nil, fmt.Errorf("%w: JWT verification secret not configured", ErrUnauthenticated)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: malformed JWT", ErrUnauthenticated)
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrUnauthenticated
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil || hdr.Alg != "HS256" {
		return nil, fmt.Errorf("%w: unsupported JWT algorithm", ErrUnauthenticated)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	expectedSig := mac.Sum(nil)
	actualSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || subtle.ConstantTimeCompare(expectedSig, actualSig) != 1 {
		return nil, fmt.Errorf("%w: invalid JWT signature", ErrUnauthenticated)
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrUnauthenticated
	}
	var claims jwtClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, ErrUnauthenticated
	}
	now := time.Now().Unix()
	const leeway int64 = 30
	if claims.Exp <= 0 || now > claims.Exp+leeway {
		return nil, fmt.Errorf("%w: JWT expired or missing exp", ErrUnauthenticated)
	}
	if claims.Nbf > 0 && now+leeway < claims.Nbf {
		return nil, fmt.Errorf("%w: JWT not yet valid (nbf)", ErrUnauthenticated)
	}
	if expectedIss := strings.TrimSpace(os.Getenv("JWT_ISSUER")); expectedIss != "" && claims.Iss != expectedIss {
		return nil, fmt.Errorf("%w: JWT issuer mismatch", ErrUnauthenticated)
	}
	if expectedAud := strings.TrimSpace(os.Getenv("JWT_AUDIENCE")); expectedAud != "" && !matchesAudience(claims.Aud, expectedAud) {
		return nil, fmt.Errorf("%w: JWT audience mismatch", ErrUnauthenticated)
	}
	return &claims, nil
}

func matchesAudience(aud any, expected string) bool {
	switch v := aud.(type) {
	case string:
		return v == expected
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == expected {
				return true
			}
		}
	}
	return false
}
