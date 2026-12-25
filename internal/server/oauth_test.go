package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuwcodebox/strandock/internal/store"
)

func TestMCPAuthorizationCodeLifecycle(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "server.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := strings.Repeat("a", 32)
	const issuer = "https://strandock.example.com"
	handler, err := NewHTTP(NewCore(db), HTTPConfig{AdminToken: admin, ClientToken: strings.Repeat("b", 32), DraftToken: strings.Repeat("c", 32), PublicURL: issuer}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path, token, body, contentType string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, b
	}
	postForm := func(path string, v url.Values) (*http.Response, []byte) {
		return do("POST", path, "", v.Encode(), "application/x-www-form-urlencoded")
	}
	res, _ := do("POST", "/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "application/json")
	if res.StatusCode != 401 || !strings.Contains(res.Header.Get("WWW-Authenticate"), issuer+"/.well-known/oauth-protected-resource/mcp") {
		t.Fatalf("missing discovery challenge: %d %s", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
	res, body := do("GET", "/.well-known/oauth-authorization-server", "", "", "")
	if res.StatusCode != 200 || !strings.Contains(string(body), "\"S256\"") || !strings.Contains(string(body), issuer+"/oauth/token") {
		t.Fatalf("invalid OAuth metadata: %s", body)
	}
	res, body = do("POST", "/oauth/register", "", `{"redirect_uris":["https://invalid.example/callback"],"token_endpoint_auth_method":"none"}`, "application/json")
	if res.StatusCode != 400 {
		t.Fatalf("invalid dynamic redirect accepted: %d", res.StatusCode)
	}
	res, body = do("POST", "/oauth/register", "", `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"token_endpoint_auth_method":"none"}`, "application/json")
	if res.StatusCode != 201 {
		t.Fatalf("registration failed: %d %s", res.StatusCode, body)
	}
	var registered struct {
		ID string `json:"client_id"`
	}
	if err := json.Unmarshal(body, &registered); err != nil || registered.ID == "" {
		t.Fatalf("missing client id: %v", err)
	}
	res, body = do("POST", "/v1/admin/mcp-codes", admin, `{}`, "application/json")
	if res.StatusCode != 200 {
		t.Fatalf("issue owner code: %d %s", res.StatusCode, body)
	}
	var owner struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &owner); err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("x", 43)
	sum := sha256.Sum256([]byte(verifier))
	params := url.Values{"client_id": {registered.ID}, "redirect_uri": {mcpRedirect}, "resource": {issuer + "/mcp"}, "scope": {mcpScope}, "state": {"test-state"}, "response_type": {"code"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "owner_code": {owner.Code}}
	params.Del("owner_code")
	res, _ = do("GET", "/oauth/authorize?"+params.Encode(), "", "", "")
	params.Set("owner_code", owner.Code)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "form-action 'self' "+mcpRedirect+";") {
		t.Fatalf("OAuth form must permit the exact registered callback: %s", res.Header.Get("Content-Security-Policy"))
	}
	params.Set("redirect_uri", "https://invalid.example/callback")
	res, _ = postForm("/oauth/authorize", params)
	if res.StatusCode != 400 {
		t.Fatalf("unregistered redirect accepted: %d", res.StatusCode)
	}
	params.Set("redirect_uri", mcpRedirect)
	res, _ = postForm("/oauth/authorize", params)
	if res.StatusCode != 303 {
		t.Fatalf("authorization failed: %d", res.StatusCode)
	}
	redirect, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if redirect.Query().Get("iss") != issuer || redirect.Query().Get("state") != "test-state" {
		t.Fatalf("wrong authorization callback: %s", redirect)
	}
	code := redirect.Query().Get("code")
	res, _ = postForm("/oauth/authorize", params)
	if res.StatusCode != 400 {
		t.Fatal("owner code was reusable")
	}
	tokenForm := url.Values{"client_id": {registered.ID}, "grant_type": {"authorization_code"}, "resource": {issuer + "/mcp"}, "redirect_uri": {mcpRedirect}, "code": {code}, "code_verifier": {strings.Repeat("y", 43)}}
	res, _ = postForm("/oauth/token", tokenForm)
	if res.StatusCode != 400 {
		t.Fatal("incorrect PKCE verifier accepted")
	}
	tokenForm.Set("code_verifier", verifier)
	res, body = postForm("/oauth/token", tokenForm)
	if res.StatusCode != 200 {
		t.Fatalf("exchange failed: %d %s", res.StatusCode, body)
	}
	var first oauthTokenResponse
	if err := json.Unmarshal(body, &first); err != nil {
		t.Fatal(err)
	}
	res, _ = postForm("/oauth/token", tokenForm)
	if res.StatusCode != 400 {
		t.Fatal("authorization code was reusable")
	}
	res, _ = do("GET", "/v1/workers", first.AccessToken, "", "")
	if res.StatusCode != 401 {
		t.Fatal("MCP token accepted outside its resource")
	}
	rpc := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	res, body = do("POST", "/mcp", first.AccessToken, rpc, "application/json")
	if res.StatusCode != 200 || !strings.Contains(string(body), "list_workers") {
		t.Fatalf("authenticated MCP failed: %d %s", res.StatusCode, body)
	}
	refresh := url.Values{"client_id": {registered.ID}, "grant_type": {"refresh_token"}, "resource": {issuer + "/mcp"}, "refresh_token": {first.RefreshToken}}
	res, body = postForm("/oauth/token", refresh)
	if res.StatusCode != 200 {
		t.Fatalf("refresh failed: %d %s", res.StatusCode, body)
	}
	var second oauthTokenResponse
	if err := json.Unmarshal(body, &second); err != nil {
		t.Fatal(err)
	}
	res, _ = postForm("/oauth/token", refresh)
	if res.StatusCode != 400 {
		t.Fatal("used refresh token was reusable")
	}
	res, _ = do("POST", "/mcp", first.AccessToken, rpc, "application/json")
	if res.StatusCode != 401 {
		t.Fatal("rotated access token remained valid")
	}
	res, _ = postForm("/oauth/revoke", url.Values{"client_id": {registered.ID}, "token": {second.RefreshToken}})
	if res.StatusCode != 200 {
		t.Fatal("revocation failed")
	}
	res, _ = do("POST", "/mcp", second.AccessToken, rpc, "application/json")
	if res.StatusCode != 401 {
		t.Fatal("revoked access token remained valid")
	}
}
