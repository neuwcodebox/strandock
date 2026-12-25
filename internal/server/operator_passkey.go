package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/neuwcodebox/strandock/internal/store"
)

const maxOperatorPasskeys = 16
const operatorPasskeys = "operator_passkeys"

type passkeyAuth struct {
	api *webauthn.WebAuthn
	key string
}

func newPasskeyAuth(host, origin string) (*passkeyAuth, error) {
	// Preserve HTTPS IP configurations for token-based review. WebAuthn RP IDs
	// require a domain, and the public host is the narrowest RP ID.
	if net.ParseIP(host) != nil {
		return nil, nil
	}
	timeout := webauthn.TimeoutConfig{Enforce: true, Timeout: ceremonyTTL, TimeoutUVD: ceremonyTTL}
	api, err := webauthn.New(&webauthn.Config{
		RPID: host, RPDisplayName: "Strandock", RPOrigins: []string{origin},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementRequired, UserVerification: protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{Registration: timeout, Login: timeout},
	})
	if err != nil {
		return nil, err
	}
	return &passkeyAuth{api: api, key: origin}, nil
}

type passkeyCeremony struct {
	webauthn.SessionData
	expires time.Time
	label   string // Set only for token-authorized registrations.
}

type operatorPasskey struct {
	Label      string
	Added      time.Time
	Credential webauthn.Credential
}

func (p operatorPasskey) ID() string {
	return base64.RawURLEncoding.EncodeToString(p.Credential.ID)
}

type passkeyAccount struct {
	Handle []byte
	Keys   []operatorPasskey
}

func (u passkeyAccount) WebAuthnID() []byte          { return u.Handle }
func (u passkeyAccount) WebAuthnName() string        { return "operator" }
func (u passkeyAccount) WebAuthnDisplayName() string { return "Strandock operator" }
func (u passkeyAccount) WebAuthnCredentials() []webauthn.Credential {
	credentials := make([]webauthn.Credential, 0, len(u.Keys))
	for _, p := range u.Keys {
		credentials = append(credentials, p.Credential)
	}
	return credentials
}

func (u passkeyAccount) index(id string) int {
	for i, p := range u.Keys {
		if p.ID() == id {
			return i
		}
	}
	return -1
}

func (p *passkeyAuth) load(ctx context.Context, db *store.DB) (account passkeyAccount, err error) {
	err = db.Update(ctx, func(t *store.Tx) error {
		err := t.Get(operatorPasskeys, p.key, &account)
		if errors.Is(err, store.ErrNotFound) {
			account.Handle = make([]byte, 32)
			_, _ = rand.Read(account.Handle)
			// Persist the opaque account handle before issuing any challenge.
			return t.Put(operatorPasskeys, p.key, account)
		}
		return err
	})
	return account, err
}

func (p *passkeyAuth) save(ctx context.Context, db *store.DB, account passkeyAccount) error {
	return db.Update(ctx, func(t *store.Tx) error { return t.Put(operatorPasskeys, p.key, account) })
}

func (h *HTTP) passkeyJSON(fn func(http.ResponseWriter, *http.Request, []byte) (any, error)) http.HandlerFunc {
	return h.publicBody(64<<10, func(w http.ResponseWriter, r *http.Request) {
		if !h.operator.sameOrigin(r) {
			reply(w, nil, problem("forbidden", "origin mismatch; use the configured public HTTPS address"))
			return
		}
		if h.operator.passkeys == nil {
			reply(w, nil, problem("invalid", "passkeys require a public HTTPS URL with a domain name"))
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			reply(w, nil, problem("invalid", "JSON required"))
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			reply(w, nil, problem("invalid", "invalid passkey request"))
			return
		}
		value, err := fn(w, r, body)
		reply(w, value, err)
	})
}

func (h *HTTP) beginPasskey(w http.ResponseWriter, r *http.Request, body []byte, register bool) (any, error) {
	var input struct{ Token, Label string }
	if err := json.Unmarshal(body, &input); err != nil {
		return nil, problem("invalid", "invalid passkey request")
	}
	label := ""
	if register {
		if !same(input.Token, h.cfg.AdminToken) {
			return nil, problem("unauthorized", "the operator access token is not valid")
		}
		label = strings.TrimSpace(input.Label)
		if label == "" || len(label) > 80 {
			return nil, problem("invalid", "enter a device name of at most 80 bytes")
		}
	}

	a := h.operator
	a.mu.Lock()
	defer a.mu.Unlock()
	now := h.core.now()
	for key, flow := range a.ceremonies {
		if !now.Before(flow.expires) {
			delete(a.ceremonies, key)
		}
	}
	delete(a.ceremonies, cookieKey(r, ceremonyCookie))
	if len(a.ceremonies) >= 256 {
		return nil, problem("rate_limit", "too many pending passkey requests; try again shortly")
	}
	account, err := a.passkeys.load(r.Context(), h.core.db)
	if err != nil {
		return nil, err
	}
	var options any
	var session *webauthn.SessionData
	if register {
		if len(account.Keys) >= maxOperatorPasskeys {
			return nil, problem("invalid", "remove an old passkey before registering another")
		}
		exclusions := webauthn.Credentials(account.WebAuthnCredentials()).CredentialDescriptors()
		options, session, err = a.passkeys.api.BeginRegistration(account, webauthn.WithExclusions(exclusions),
			webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired))
	} else {
		if len(account.Keys) == 0 {
			return nil, problem("not_found", "register an operator passkey first or use the access token to review")
		}
		options, session, err = a.passkeys.api.BeginLogin(account, webauthn.WithUserVerification(protocol.VerificationRequired))
	}
	if err != nil {
		return nil, err
	}
	value := rand.Text()
	a.ceremonies[sha256.Sum256([]byte(value))] = passkeyCeremony{*session, now.Add(ceremonyTTL), label}
	a.cookie(w, ceremonyCookie, value, ceremonyTTL, http.SameSiteStrictMode)
	return options, nil
}

func (h *HTTP) finishPasskey(w http.ResponseWriter, r *http.Request, body []byte, register bool) (any, error) {
	a := h.operator
	a.mu.Lock()
	defer a.mu.Unlock()
	key := cookieKey(r, ceremonyCookie)
	flow := a.ceremonies[key]
	delete(a.ceremonies, key)
	a.cookie(w, ceremonyCookie, "", 0, http.SameSiteStrictMode)
	now := h.core.now()
	if !now.Before(flow.expires) || register != (flow.label != "") {
		return nil, problem("unauthorized", "passkey request expired or already used; start again")
	}
	account, err := a.passkeys.load(r.Context(), h.core.db)
	if err != nil {
		return nil, err
	}
	// The bounded body is read before taking mu, including for a slow client.
	r.Body = io.NopCloser(bytes.NewReader(body))
	if register {
		credential, err := a.passkeys.api.FinishRegistration(account, flow.SessionData, r)
		if err != nil {
			return nil, problem("unauthorized", "passkey registration failed; check your device and public address, then try again")
		}
		entry := operatorPasskey{Label: flow.label, Added: now, Credential: *credential}
		if len(account.Keys) >= maxOperatorPasskeys || account.index(entry.ID()) >= 0 {
			return nil, problem("conflict", "passkey already registered or device limit reached")
		}
		account.Keys = append(account.Keys, entry)
	} else {
		credential, err := a.passkeys.api.FinishLogin(account, flow.SessionData, r)
		if err != nil {
			return nil, problem("unauthorized", "passkey sign-in failed; try again or use operator recovery")
		}
		if credential.Authenticator.CloneWarning {
			return nil, problem("unauthorized", "passkey counter check failed; use another passkey or operator recovery")
		}
		i := account.index(base64.RawURLEncoding.EncodeToString(credential.ID))
		if i < 0 {
			return nil, problem("unauthorized", "passkey is no longer registered")
		}
		account.Keys[i].Credential = *credential
	}
	if err := a.passkeys.save(r.Context(), h.core.db, account); err != nil {
		return nil, err
	}
	if err := a.issueSession(w, r, now, false); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func (h *HTTP) recoverOperator(w http.ResponseWriter, r *http.Request, body []byte) (any, error) {
	var input struct{ Token, Action, ID string }
	if json.Unmarshal(body, &input) != nil {
		return nil, problem("invalid", "invalid recovery request")
	}
	if !same(input.Token, h.cfg.AdminToken) {
		return nil, problem("unauthorized", "the operator access token is not valid")
	}
	a := h.operator
	a.mu.Lock()
	defer a.mu.Unlock()
	switch input.Action {
	case "sessions":
	case "remove", "reset":
		account, err := a.passkeys.load(r.Context(), h.core.db)
		if err != nil {
			return nil, err
		}
		if input.Action == "reset" {
			account.Keys = nil
		} else {
			i := account.index(input.ID)
			if i < 0 {
				return nil, problem("not_found", "passkey not found")
			}
			account.Keys = append(account.Keys[:i], account.Keys[i+1:]...)
		}
		if err := a.passkeys.save(r.Context(), h.core.db, account); err != nil {
			return nil, err
		}
	default:
		return nil, problem("invalid", "choose a recovery action")
	}
	clear(a.sessions)
	clear(a.ceremonies)
	a.cookie(w, a.sessionCookie(), "", 0, http.SameSiteLaxMode)
	a.cookie(w, ceremonyCookie, "", 0, http.SameSiteStrictMode)
	return map[string]bool{"ok": true}, nil
}
