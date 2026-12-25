package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	reviewTTL      = 10 * time.Minute
	operatorIdle   = 30 * time.Minute
	operatorMaxAge = 12 * time.Hour
	ceremonyTTL    = 3 * time.Minute

	operatorCookie = "__Host-strandock-operator"
	ceremonyCookie = "__Host-strandock-passkey"
	reviewCookie   = "strandock_review"
)

type browserSession struct {
	secret        string
	scope         string // Empty for a reusable passkey session.
	idle, expires time.Time
}

func (s browserSession) csrf(path, revision string) string {
	if s.secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(s.secret))
	_, _ = mac.Write([]byte(path + "\n" + revision))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

type operatorAuth struct {
	origin, prefix string
	secure         bool
	mu             sync.Mutex
	sessions       map[[32]byte]browserSession
	ceremonies     map[[32]byte]passkeyCeremony
	passkeys       *passkeyAuth
}

func publicOrigin(u *url.URL) string {
	host := strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		host = strings.TrimSuffix(host, ":"+u.Port())
	}
	return u.Scheme + "://" + host
}

func newOperatorAuth(u *url.URL) (*operatorAuth, error) {
	a := &operatorAuth{
		origin: publicOrigin(u), prefix: strings.TrimSuffix(u.EscapedPath(), "/"), secure: u.Scheme == "https",
		sessions: make(map[[32]byte]browserSession), ceremonies: make(map[[32]byte]passkeyCeremony),
	}
	var err error
	if a.secure {
		a.passkeys, err = newPasskeyAuth(strings.ToLower(u.Hostname()), a.origin)
	}
	return a, err
}

func (a *operatorAuth) sameOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	return len(origins) == 1 && origins[0] == a.origin
}

func (a *operatorAuth) publicURL() string {
	return a.origin + a.prefix
}

func cookieKey(r *http.Request, name string) [32]byte {
	c, err := r.Cookie(name)
	if err != nil || len(c.Value) < 26 || len(c.Value) > 128 {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(c.Value))
}

func (a *operatorAuth) sessionCookie() string {
	if a.secure {
		return operatorCookie
	}
	return reviewCookie
}

func (a *operatorAuth) cookie(w http.ResponseWriter, name, value string, age time.Duration, mode http.SameSite) {
	maxAge := int(age / time.Second)
	if value == "" {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		Secure: a.secure, HttpOnly: true, SameSite: mode,
	})
}

func (a *operatorAuth) session(r *http.Request, now time.Time) browserSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := cookieKey(r, a.sessionCookie())
	s := a.sessions[key]
	if !now.Before(s.expires) || !now.Before(s.idle) {
		delete(a.sessions, key)
		return browserSession{}
	}
	if s.scope == "" {
		s.idle = now.Add(operatorIdle)
		a.sessions[key] = s
		return s
	}
	if s.scope == r.URL.EscapedPath() {
		return s
	}
	return browserSession{}
}

// The caller holds mu so rotation, login completion and revocation are ordered.
func (a *operatorAuth) issueSession(w http.ResponseWriter, r *http.Request, now time.Time, scoped bool) error {
	scope := ""
	age, idle := operatorMaxAge, operatorIdle
	mode := http.SameSiteLaxMode
	if scoped {
		scope, age, idle = r.URL.EscapedPath(), reviewTTL, reviewTTL
		mode = http.SameSiteStrictMode
	}
	for key, s := range a.sessions {
		if !now.Before(s.expires) || !now.Before(s.idle) {
			delete(a.sessions, key)
		}
	}
	name := a.sessionCookie()
	delete(a.sessions, cookieKey(r, name))
	if len(a.sessions) >= 256 {
		return problem("rate_limit", "too many operator sessions; use operator recovery to sign out browsers")
	}
	value := rand.Text()
	a.sessions[sha256.Sum256([]byte(value))] = browserSession{
		secret: rand.Text(), scope: scope, expires: now.Add(age), idle: now.Add(idle),
	}
	a.cookie(w, name, value, age, mode)
	return nil
}

func (a *operatorAuth) logout(w http.ResponseWriter, r *http.Request, now time.Time, csrf string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := cookieKey(r, operatorCookie)
	s := a.sessions[key]
	if s.scope != "" || !now.Before(s.expires) || !now.Before(s.idle) || !same(csrf, s.csrf(r.URL.EscapedPath(), "")) {
		return false
	}
	delete(a.sessions, key)
	delete(a.ceremonies, cookieKey(r, ceremonyCookie))
	a.cookie(w, operatorCookie, "", 0, http.SameSiteLaxMode)
	a.cookie(w, ceremonyCookie, "", 0, http.SameSiteStrictMode)
	return true
}
