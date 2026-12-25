package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

// A predefined public OAuth client for ChatGPT. Existing API credentials are
// unchanged; OAuth credentials are scoped to the MCP resource only.
const (
	mcpOAuthClient = "strandock-chatgpt"
	mcpRedirect    = "https://chatgpt.com/connector_platform_oauth_redirect"
	mcpScope       = "strandock:client"
	ownerCodeKind  = "mcp_oauth_owner_codes"
	authCodeKind   = "mcp_oauth_codes"
	grantKind      = "mcp_oauth_grants"
	accessKind     = "mcp_oauth_access"
	refreshKind    = "mcp_oauth_refresh"
)

type oauthAuthorization struct {
	ClientID, RedirectURI, Resource, Scope, State, Challenge string
	Expires                                                  time.Time
}

type oauthGrant struct {
	ClientID, Resource, Scope, AccessHash, RefreshHash string
	ExpiresAccess, ExpiresRefresh                      time.Time
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

func (h *HTTP) issuer() string   { return strings.TrimRight(h.cfg.PublicURL, "/") }
func (h *HTTP) resource() string { return h.issuer() + "/mcp" }

func (h *HTTP) registerOAuth(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", h.oauthResource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", h.oauthResource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", h.oauthMetadata)
	mux.HandleFunc("GET /oauth/authorize", h.oauthAuthorize)
	mux.HandleFunc("POST /oauth/authorize", h.publicBody(16<<10, h.oauthAuthorize))
	mux.HandleFunc("POST /oauth/token", h.publicBody(16<<10, h.oauthToken))
	mux.HandleFunc("POST /oauth/register", h.publicBody(16<<10, h.oauthRegister))
	mux.HandleFunc("POST /oauth/revoke", h.publicBody(16<<10, h.oauthRevoke))
	mux.HandleFunc("POST /v1/admin/mcp-codes", h.only("admin", h.issueMCPOwnerCode))
}

func (h *HTTP) oauthResource(w http.ResponseWriter, _ *http.Request) {
	jsonOut(w, 200, map[string]any{
		"resource":                 h.resource(),
		"authorization_servers":    []string{h.issuer()},
		"scopes_supported":         []string{mcpScope},
		"bearer_methods_supported": []string{"header"},
	})
}

func (h *HTTP) oauthMetadata(w http.ResponseWriter, _ *http.Request) {
	base := h.issuer()
	jsonOut(w, 200, map[string]any{
		"issuer":                                         base,
		"authorization_endpoint":                         base + "/oauth/authorize",
		"token_endpoint":                                 base + "/oauth/token",
		"registration_endpoint":                          base + "/oauth/register",
		"revocation_endpoint":                            base + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"scopes_supported":                               []string{mcpScope},
		"authorization_response_iss_parameter_supported": true,
	})
}

func (h *HTTP) issueMCPOwnerCode(w http.ResponseWriter, r *http.Request) {
	code := protocol.ID() + protocol.ID()
	err := h.core.db.Update(r.Context(), func(t *store.Tx) error {
		return t.Put(ownerCodeKind, digest(code), registrationCode{Expires: h.core.now().Add(15 * time.Minute)})
	})
	reply(w, map[string]string{"code": code}, err)
}

func (h *HTTP) authorization(ctx context.Context, v url.Values) (oauthAuthorization, bool) {
	a := oauthAuthorization{ClientID: v.Get("client_id"), RedirectURI: v.Get("redirect_uri"), Resource: v.Get("resource"), Scope: v.Get("scope"), State: v.Get("state"), Challenge: v.Get("code_challenge")}
	if a.Scope == "" {
		a.Scope = mcpScope
	}
	challenge, err := base64.RawURLEncoding.DecodeString(a.Challenge)
	valid := h.validOAuthClient(ctx, a.ClientID) && a.RedirectURI == mcpRedirect && a.Resource == h.resource() &&
		a.Scope == mcpScope && len(a.State) > 0 && len(a.State) <= 1024 && len(challenge) == sha256.Size && err == nil &&
		v.Get("response_type") == "code" && v.Get("code_challenge_method") == "S256"
	return a, valid
}

var authorizeTemplate = template.Must(template.New("authorize").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect Strandock</title>
<style>body{font:16px system-ui,sans-serif;max-width:34rem;margin:3rem auto;padding:0 1rem}input,button{font:inherit;padding:.7rem;box-sizing:border-box}input{width:100%}button{margin-top:1rem}small{overflow-wrap:anywhere}</style>
<h1>Connect Strandock</h1><p>Allow ChatGPT to access registered workers, start and resume threads, and read their results. Administrative access is not granted.</p><p>Redirect: <small>{{.Auth.RedirectURI}}</small></p>
{{if .Error}}<p role="alert">{{.Error}}</p>{{end}}
<form method="post" action="/oauth/authorize">
<input type="hidden" name="client_id" value="{{.Auth.ClientID}}">
<input type="hidden" name="redirect_uri" value="{{.Auth.RedirectURI}}">
<input type="hidden" name="resource" value="{{.Auth.Resource}}">
<input type="hidden" name="scope" value="{{.Auth.Scope}}">
<input type="hidden" name="state" value="{{.Auth.State}}">
<input type="hidden" name="code_challenge" value="{{.Auth.Challenge}}">
<input type="hidden" name="code_challenge_method" value="S256">
<input type="hidden" name="response_type" value="code">
<label for="owner">One-time MCP connection code</label><input type="password" id="owner" name="owner_code" required autocomplete="one-time-code">
<button type="submit">Authorize connection</button></form></html>`))

func (h *HTTP) oauthPage(w http.ResponseWriter, a oauthAuthorization, message string, status int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' "+mcpRedirect+"; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	_ = authorizeTemplate.Execute(w, struct {
		Auth  oauthAuthorization
		Error string
	}{a, message})
}

func (h *HTTP) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	a, ok := h.authorization(r.Context(), r.Form)
	if !ok {
		oauthError(w, 400, "invalid_request")
		return
	}
	if r.Method == http.MethodGet {
		h.oauthPage(w, a, "", 200)
		return
	}
	owner := r.PostForm.Get("owner_code")
	if len(owner) != 64 {
		h.oauthPage(w, a, "Invalid or expired connection code.", 400)
		return
	}
	code := protocol.ID() + protocol.ID()
	a.Expires = h.core.now().Add(5 * time.Minute)
	err := h.core.db.Update(r.Context(), func(t *store.Tx) error {
		var v registrationCode
		if err := t.Get(ownerCodeKind, digest(owner), &v); err != nil || v.Used || !h.core.now().Before(v.Expires) {
			return errors.New("invalid owner code")
		}
		if err := t.Delete(ownerCodeKind, digest(owner)); err != nil {
			return err
		}
		return t.Put(authCodeKind, digest(code), a)
	})
	if err != nil {
		h.oauthPage(w, a, "Invalid or expired connection code.", 400)
		return
	}
	redirect, _ := url.Parse(a.RedirectURI)
	q := redirect.Query()
	q.Set("code", code)
	q.Set("state", a.State)
	q.Set("iss", h.issuer())
	redirect.RawQuery = q.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusSeeOther)
}

func oauthError(w http.ResponseWriter, status int, code string) {
	jsonOut(w, status, map[string]string{"error": code})
}

func (h *HTTP) oauthToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || !h.validOAuthClient(r.Context(), r.PostForm.Get("client_id")) || (r.PostForm.Get("resource") != h.resource() && !(r.PostForm.Get("grant_type") == "refresh_token" && r.PostForm.Get("resource") == "")) {
		oauthError(w, 400, "invalid_request")
		return
	}
	grantType := r.PostForm.Get("grant_type")
	var response oauthTokenResponse
	err := h.core.db.Update(r.Context(), func(t *store.Tx) error {
		var g oauthGrant
		var grantID string
		switch grantType {
		case "authorization_code":
			code := r.PostForm.Get("code")
			verifier := r.PostForm.Get("code_verifier")
			if len(code) != 64 || len(verifier) < 43 || len(verifier) > 128 {
				return errors.New("invalid grant")
			}
			var a oauthAuthorization
			hsh := sha256.Sum256([]byte(verifier))
			if err := t.Get(authCodeKind, digest(code), &a); err != nil || !h.core.now().Before(a.Expires) || a.ClientID != r.PostForm.Get("client_id") || a.RedirectURI != r.PostForm.Get("redirect_uri") || a.Resource != h.resource() || a.Scope != mcpScope || !same(base64.RawURLEncoding.EncodeToString(hsh[:]), a.Challenge) {
				return errors.New("invalid grant")
			}
			if err := t.Delete(authCodeKind, digest(code)); err != nil {
				return err
			}
			grantID = protocol.ID()
			g = oauthGrant{ClientID: a.ClientID, Resource: a.Resource, Scope: a.Scope}
		case "refresh_token":
			refresh := r.PostForm.Get("refresh_token")
			if len(refresh) != 64 {
				return errors.New("invalid refresh")
			}
			if err := t.Get(refreshKind, digest(refresh), &grantID); err != nil {
				return err
			}
			if err := t.Get(grantKind, grantID, &g); err != nil || !h.core.now().Before(g.ExpiresRefresh) || g.ClientID != r.PostForm.Get("client_id") || g.Resource != h.resource() || g.Scope != mcpScope || !same(g.RefreshHash, digest(refresh)) {
				return errors.New("invalid refresh")
			}
			if scope := r.PostForm.Get("scope"); scope != "" && scope != g.Scope {
				return errors.New("invalid scope")
			}
			if err := t.Delete(accessKind, g.AccessHash); err != nil {
				return err
			}
			if err := t.Delete(refreshKind, g.RefreshHash); err != nil {
				return err
			}
		default:
			return errors.New("unsupported grant")
		}
		access := "st_oauth_" + protocol.ID() + protocol.ID()
		refresh := protocol.ID() + protocol.ID()
		g.AccessHash = digest(access)
		g.RefreshHash = digest(refresh)
		g.ExpiresAccess = h.core.now().Add(time.Hour)
		g.ExpiresRefresh = h.core.now().Add(90 * 24 * time.Hour)
		if err := t.Put(grantKind, grantID, g); err != nil {
			return err
		}
		if err := t.Put(accessKind, g.AccessHash, grantID); err != nil {
			return err
		}
		if err := t.Put(refreshKind, g.RefreshHash, grantID); err != nil {
			return err
		}
		response = oauthTokenResponse{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: 3600, Scope: mcpScope}
		return nil
	})
	if err != nil {
		if grantType != "authorization_code" && grantType != "refresh_token" {
			oauthError(w, 400, "unsupported_grant_type")
		} else {
			oauthError(w, 400, "invalid_grant")
		}
		return
	}
	jsonOut(w, 200, response)
}

func (h *HTTP) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || !h.validOAuthClient(r.Context(), r.PostForm.Get("client_id")) {
		oauthError(w, 400, "invalid_request")
		return
	}
	token := r.PostForm.Get("token")
	if token == "" || len(token) > 128 {
		oauthError(w, 400, "invalid_request")
		return
	}
	err := h.core.db.Update(r.Context(), func(t *store.Tx) error {
		var id string
		if err := t.Get(accessKind, digest(token), &id); err != nil {
			if err = t.Get(refreshKind, digest(token), &id); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				return err
			}
		}
		var g oauthGrant
		if err := t.Get(grantKind, id, &g); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}
		if g.ClientID != r.PostForm.Get("client_id") {
			return nil
		}
		if err := t.Delete(accessKind, g.AccessHash); err != nil {
			return err
		}
		if err := t.Delete(refreshKind, g.RefreshHash); err != nil {
			return err
		}
		return t.Delete(grantKind, id)
	})
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *HTTP) oauthAuthorized(ctx context.Context, token string) bool {
	if !strings.HasPrefix(token, "st_oauth_") || len(token) != len("st_oauth_")+64 {
		return false
	}
	err := h.core.db.Update(ctx, func(t *store.Tx) error {
		var id string
		if err := t.Get(accessKind, digest(token), &id); err != nil {
			return err
		}
		var g oauthGrant
		if err := t.Get(grantKind, id, &g); err != nil {
			return err
		}
		if !same(g.AccessHash, digest(token)) || !h.validOAuthClient(ctx, g.ClientID) || g.Resource != h.resource() || g.Scope != mcpScope || !h.core.now().Before(g.ExpiresAccess) {
			return errors.New("invalid access")
		}
		return nil
	})
	return err == nil
}

const oauthClientPrefix = "strandock-dcr-"

// Public client registrations have one permitted callback and no secret.
// Authenticate the identifier itself so unauthenticated registration cannot
// fill the database. The existing client credential is never disclosed.
func (h *HTTP) signedOAuthClient(nonce string) string {
	mac := hmac.New(sha256.New, []byte(h.cfg.ClientToken))
	_, _ = mac.Write([]byte("strandock-mcp-client:" + nonce))
	return oauthClientPrefix + nonce + "." + hex.EncodeToString(mac.Sum(nil))
}

func (h *HTTP) validOAuthClient(_ context.Context, id string) bool {
	if id == mcpOAuthClient {
		return true
	}
	if !strings.HasPrefix(id, oauthClientPrefix) {
		return false
	}
	nonce, _, ok := strings.Cut(strings.TrimPrefix(id, oauthClientPrefix), ".")
	if !ok || len(nonce) != 32 {
		return false
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return false
	}
	return same(id, h.signedOAuthClient(nonce))
}

// Register public PKCE clients for the verified stable ChatGPT callback.
// Other MCP clients can continue using the existing client bearer credential.
func (h *HTTP) oauthRegister(w http.ResponseWriter, r *http.Request) {
	var metadata struct {
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&metadata); err != nil || len(metadata.RedirectURIs) != 1 || metadata.RedirectURIs[0] != mcpRedirect || metadata.TokenEndpointAuthMethod != "none" {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	id := h.signedOAuthClient(protocol.ID())
	jsonOut(w, 201, map[string]any{"client_id": id, "client_id_issued_at": h.core.now().Unix(), "redirect_uris": metadata.RedirectURIs, "token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
}
