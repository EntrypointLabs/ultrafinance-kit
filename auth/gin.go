package auth

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// claimsKey is the private key used to store caller details on a request.
type claimsKey struct{}

// RequireServiceJWT lets a request through only if it comes from a backend service with the given scope.
func RequireServiceJWT(v *Verifier, audience, scope string) gin.HandlerFunc {
	return guard(v, audience, false, func(c *Claims) error {
		if c.Kind != Service {
			return forbidden(reasonKind)
		}
		if scope != "" && !c.HasScope(scope) {
			return forbidden(reasonScope)
		}
		return nil
	})
}

// RequireUserJWT lets a request through only if it comes from a signed-in user.
func RequireUserJWT(v *Verifier, audience string) gin.HandlerFunc {
	return guard(v, audience, false, requireUser)
}

// RequireUserRole lets a request through only if it comes from a signed-in user with the given role.
func RequireUserRole(v *Verifier, audience, role string) gin.HandlerFunc {
	if role == "" {
		panic("auth: RequireUserRole needs a role")
	}
	return guard(v, audience, false, func(c *Claims) error {
		if err := requireUser(c); err != nil {
			return err
		}
		if !c.HasRole(role) {
			return forbidden(reasonRole)
		}
		return nil
	})
}

// OptionalUserJWT lets anonymous requests through but checks the user if a token is sent.
func OptionalUserJWT(v *Verifier, audience string) gin.HandlerFunc {
	return guard(v, audience, true, requireUser)
}

// RequireAnyJWT lets a request through for any valid user or service token.
func RequireAnyJWT(v *Verifier, audience string) gin.HandlerFunc {
	return guard(v, audience, false, func(*Claims) error { return nil })
}

// ExtractBearer pulls the token out of a single well-formed Bearer authorization header.
func ExtractBearer(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t") {
		return "", false
	}
	return token, true
}

// ClaimsFrom returns the caller details saved on the request by a guard.
func ClaimsFrom(c *gin.Context) (*Claims, bool) {
	v, ok := c.Get(claimsKey{})
	if !ok {
		return nil, false
	}
	claims, ok := v.(*Claims)
	return claims, ok && claims != nil
}

// requireUser rejects callers that are not users.
func requireUser(c *Claims) error {
	if c.Kind != User {
		return forbidden(reasonKind)
	}
	return nil
}

// guard builds a request check that verifies the token, runs an extra rule and saves the caller details.
func guard(v *Verifier, audience string, optional bool, allow func(*Claims) error) gin.HandlerFunc {
	if v == nil || audience == "" {
		panic("auth: guards need a verifier and an audience")
	}
	return func(c *gin.Context) {
		raw, ok := ExtractBearer(c.Request)
		if !ok && optional && len(c.Request.Header.Values("Authorization")) == 0 {
			c.Next()
			return
		}
		claims, err := v.authorize(c, raw, ok, audience, allow)
		if err != nil {
			v.reject(c, err)
			return
		}
		c.Set(claimsKey{}, claims)
		c.Next()
	}
}

// authorize checks the token, its intended receiver and the extra rule, and returns the caller details.
func (v *Verifier) authorize(c *gin.Context, raw string, hasBearer bool, audience string, allow func(*Claims) error) (*Claims, error) {
	if !hasBearer {
		return nil, unauthenticated(reasonMissingToken, nil)
	}
	claims, err := v.Verify(c.Request.Context(), raw)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(claims.Audience, v.audienceFor(claims.Issuer, audience)) {
		return nil, unauthenticated(reasonAudience, nil)
	}
	if err := allow(claims); err != nil {
		return nil, err
	}
	return claims, nil
}

// audienceFor returns the audience an issuer's tokens must carry: the issuer's own when it has one, else the guard's.
func (v *Verifier) audienceFor(issuer, audience string) string {
	if is, ok := v.fetcher.issuers[issuer]; ok && is.Audience != "" {
		return is.Audience
	}
	return audience
}

// reject logs why a request was refused and replies with a plain 401 or 403.
func (v *Verifier) reject(c *gin.Context, err error) {
	status, message := http.StatusUnauthorized, "unauthorized"
	if errors.Is(err, ErrForbidden) {
		status, message = http.StatusForbidden, "forbidden"
	} else {
		c.Header("WWW-Authenticate", "Bearer")
	}
	reason, cause := "unknown", err
	var authErr *Error
	if errors.As(err, &authErr) {
		reason, cause = authErr.Reason, authErr.Err
	}
	v.logger.Info("request rejected",
		zap.Int("status", status),
		zap.String("reason", reason),
		zap.String("method", c.Request.Method),
		zap.String("path", c.Request.URL.Path),
		zap.NamedError("cause", cause),
	)
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}
