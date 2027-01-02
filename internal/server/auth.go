package server

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"nft/internal/db"
)

const (
	sessionCookie = "nft_session"
	flashCookie   = "nft_flash"
	sessionTTL    = 12 * time.Hour
)

type ctxKey int

const userKey ctxKey = iota

func userFromCtx(ctx context.Context) *db.User {
	v, _ := ctx.Value(userKey).(*db.User)
	return v
}

func (s *Server) requireRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := userFromCtx(r.Context())
			if u == nil || u.Role != role {
				http.Error(w, "权限不足", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil || c.Value == "" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		u, err := db.GetSessionUser(s.DB, c.Value)
		if err != nil || u == nil {
			http.SetCookie(w, newSessionCookie(r, "", -1))
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if u.Disabled {
			http.Error(w, "账号已被禁用", http.StatusForbidden)
			return
		}
		ctx := context.WithValue(r.Context(), userKey, u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// isSecureRequest reports whether the request reached us over HTTPS, either
// directly (r.TLS set) or via a trusted reverse proxy terminating TLS
// (X-Forwarded-Proto: https). Used to decide whether to set the Secure flag
// on cookies so we don't break plain-HTTP local/dev setups.
func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && isTrustedProxy(ip) {
		if proto := r.Header.Get("X-Forwarded-Proto"); strings.EqualFold(proto, "https") {
			return true
		}
	}
	return false
}

// sessionCookie value helpers keep the Secure/HttpOnly/SameSite attributes
// consistent across login, logout and expiry paths.
func newSessionCookie(r *http.Request, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	}
}

// hostKey normalizes a host[:port] for equality checks: lowercase, strip a
// trailing default port, and accept bare host vs host:port as the same site.
func hostKey(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	if h == "" {
		return ""
	}
	// X-Forwarded-Host may be a comma-separated list; take the first.
	if i := strings.IndexByte(h, ','); i >= 0 {
		h = strings.TrimSpace(h[:i])
	}
	if host, port, err := net.SplitHostPort(h); err == nil {
		if port == "80" || port == "443" {
			return host
		}
		return host + ":" + port
	}
	return h
}

// requestHostCandidates returns Host values the browser Origin may legitimately
// match: the immediate Host header plus X-Forwarded-Host when the peer is a
// trusted reverse proxy (or loopback, which isTrustedProxy already covers).
func requestHostCandidates(r *http.Request) []string {
	out := []string{hostKey(r.Host)}
	xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if xfh == "" {
		return out
	}
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr
	}
	if ip := net.ParseIP(remote); ip == nil || !isTrustedProxy(ip) {
		return out
	}
	for _, part := range strings.Split(xfh, ",") {
		if k := hostKey(part); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// sameOrigin enforces that a state-changing request originates from the same
// host it targets, mitigating CSRF for cookie-authenticated requests.
//
// Modern browsers send Sec-Fetch-Site on credentialed fetches; trust that first
// (same-origin / same-site). Fall back to Origin/Referer host matching against
// Host and trusted X-Forwarded-Host, with port-tolerant comparison so reverse
// proxies that rewrite Host no longer false-reject the panel UI.
func sameOrigin(r *http.Request) bool {
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Site")) {
	case "same-origin", "same-site":
		return true
	case "cross-site":
		return false
	}

	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = r.Header.Get("Referer")
	}
	if origin == "" {
		// Browsers attach Origin (or at least Referer) to cross-site state
		// changes; absence is anomalous for a browser — fail closed. Non-browser
		// clients should use Bearer tokens, which skip this middleware path.
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	want := hostKey(u.Host)
	for _, cand := range requestHostCandidates(r) {
		if cand != "" && cand == want {
			return true
		}
	}
	return false
}

// csrfProtect rejects cross-site state-changing requests. Safe methods and
// Bearer-token authenticated requests (which the browser can't forge because
// it won't auto-attach the token) are exempt.
func (s *Server) csrfProtect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			next.ServeHTTP(w, r)
			return
		}
		if !sameOrigin(r) {
			jsonErr(w, http.StatusForbidden, "跨站请求被拒绝")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setFlash carries the same cookie attributes as the session cookie:
// HttpOnly + SameSite=Lax always, Secure whenever the request itself
// arrived over HTTPS (directly or via a trusted proxy), so plain-HTTP
// local setups keep working.
func setFlash(w http.ResponseWriter, r *http.Request, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name:     flashCookie,
		Value:    url.QueryEscape(msg),
		Path:     "/",
		MaxAge:   30,
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func HashPassword(p string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

// dummyPwHash is a valid bcrypt hash of a random password, computed once. When
// a login targets a non-existent user we still run a bcrypt comparison against
// it so the response time doesn't reveal whether the username exists.
var dummyPwHash = func() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("nft-nonexistent-user-placeholder"), bcrypt.DefaultCost)
	if err != nil {
		// bcrypt only errors on absurd cost; DefaultCost is fine. Fall back to
		// an empty slice — CompareHashAndPassword will just return an error,
		// which still burns comparable time on the malformed-hash path.
		return nil
	}
	return h
}()
