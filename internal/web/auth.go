package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "raidho_admin"
	sessionTTL    = 12 * time.Hour
	// After this many failures in a row, each attempt waits 1 s, 2 s, 4 s, …
	// up to about 17 minutes.
	freeTries = 5
)

// In memory only: a restart logs the admin out.
type sessions struct {
	mu sync.Mutex
	m  map[[32]byte]time.Time // SHA-256 of the cookie value → expiry
}

func (s *sessions) create(now time.Time) (string, time.Time) {
	token := hex.EncodeToString(randomBytes(32))
	expires := now.Add(sessionTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, exp := range s.m {
		if !exp.After(now) {
			delete(s.m, k)
		}
	}
	s.m[sha256.Sum256([]byte(token))] = expires
	return token, expires
}

func (s *sessions) valid(token string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.m[sha256.Sum256([]byte(token))]
	return ok && exp.After(now)
}

func (s *sessions) drop(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, sha256.Sum256([]byte(token)))
}

type throttle struct {
	mu       sync.Mutex
	failures int
	until    time.Time
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.adminVia(r) == "" {
			if r.Header.Get("Authorization") != "" {
				s.Log.Warn("admin auth failed", "path", r.URL.Path, "remote", r.RemoteAddr)
			}
			writeError(w, http.StatusUnauthorized, "admin login required")
			return
		}
		h(w, r)
	}
}

func (s *Server) adminVia(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); s.tokenHash != nil && len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		sum := sha256.Sum256([]byte(strings.TrimSpace(auth[7:])))
		if subtle.ConstantTimeCompare(sum[:], s.tokenHash) == 1 {
			return "token"
		}
	}
	if c, err := r.Cookie(sessionCookie); err == nil && s.sessions.valid(c.Value, s.Now()) {
		return "session"
	}
	return ""
}

type AdminSessionResponse struct {
	Admin  bool      `json:"admin"`
	Via    string    `json:"via"`
	Now    time.Time `json:"now"`
	TZ     string    `json:"tz,omitempty"`
	TZAbbr string    `json:"tz_abbr,omitempty"`
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	now := s.Now()
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, AdminSessionResponse{
		Admin: true, Via: s.adminVia(r), Now: now, TZ: tz, TZAbbr: tzAbbr,
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if s.password == nil {
		s.Log.Warn("admin login rejected", "reason", "unconfigured", "remote", r.RemoteAddr)
		writeError(w, http.StatusForbidden, "password login is not configured")
		return
	}
	if wait, ok := s.checkPassword(req.Password); !ok {
		if wait > 0 {
			s.Log.Warn("admin login throttled", "remote", r.RemoteAddr, "retry_after", wait)
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())))
			writeError(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed logins; try again in %s", wait))
			return
		}
		s.Log.Warn("admin login failed", "remote", r.RemoteAddr)
		writeError(w, http.StatusForbidden, "wrong password")
		return
	}
	s.Log.Info("admin login", "via", "password", "remote", r.RemoteAddr)
	token, expires := s.sessions.create(s.Now())
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", Expires: expires, MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// Attempts run one at a time because each argon2id hash takes 64 MiB.
func (s *Server) checkPassword(password string) (wait time.Duration, ok bool) {
	t := &s.throttle
	t.mu.Lock()
	defer t.mu.Unlock()
	now := s.Now()
	if now.Before(t.until) {
		return max(t.until.Sub(now).Round(time.Second), time.Second), false
	}
	if !s.password.matches(password) {
		t.failures++
		if t.failures >= freeTries {
			t.until = now.Add(time.Second << min(t.failures-freeTries, 10))
		}
		return 0, false
	}
	t.failures, t.until = 0, time.Time{}
	return 0, true
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.drop(c.Value)
		s.Log.Info("admin logout", "remote", r.RemoteAddr)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
