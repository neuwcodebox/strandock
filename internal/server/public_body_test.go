package server

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func TestPublicRegistrationBodyLimitsSlowReadersAndConcurrency(t *testing.T) {
	c, _ := newLimitedCore(t)
	h := &HTTP{core: c, publicBodySlots: make(chan struct{}, 1), publicBodyTimeout: 100 * time.Millisecond}
	srv := httptest.NewServer(h.publicBody(8<<10, h.register))
	defer srv.Close()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: "POST"})
	if err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatal("slow body was not bounded")
		}
	} else {
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("unexpected slow registration status %d", resp.StatusCode)
		}
	}
	client := &http.Client{Timeout: 2 * time.Second}
	h.publicBodySlots <- struct{}{}
	resp, err = client.Post(srv.URL, "application/json", strings.NewReader("{}"))
	<-h.publicBodySlots
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("expected concurrency refusal, got %d", resp.StatusCode)
	}
	resp, err = client.Post(srv.URL, "application/json", strings.NewReader(strings.Repeat("x", (8<<10)+1)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 413 {
		t.Fatalf("expected size refusal, got %d", resp.StatusCode)
	}
}

func TestRegistrationCodeFormatIsBounded(t *testing.T) {
	c, _ := newLimitedCore(t)
	for _, code := range []string{strings.Repeat("a", 33), strings.Repeat("z", 32), ""} {
		_, err := c.Register(context.Background(), protocol.Registration{Code: code, Name: "worker", Description: "fixture"})
		errorCode(t, err, "unauthorized")
	}
}

func TestAuthenticatedRESTAndMCPBodyAdmission(t *testing.T) {
	const draftToken = "draft-token"
	const adminToken = "admin-token"
	h := &HTTP{
		cfg:           HTTPConfig{AdminToken: adminToken, ClientToken: "client-token", DraftToken: draftToken},
		authBodySlots: make(chan struct{}, 1), draftBodySlots: make(chan struct{}, 1),
		authBodyTimeout: 100 * time.Millisecond,
	}
	decodeBody := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if decode(w, r, &body) {
			w.WriteHeader(http.StatusNoContent)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/drafts", h.only("read", decodeBody))
	mux.HandleFunc("POST /mcp", h.authBody(decodeBody))
	mux.HandleFunc("GET /v1/workers", h.only("read", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := &http.Client{Timeout: 2 * time.Second}
	request := func(method, path, token, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for _, path := range []string{"/v1/drafts", "/mcp"} {
		t.Run(path, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{", path, draftToken); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: "POST"})
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					t.Fatal("authenticated slow body was not bounded")
				}
			} else {
				resp.Body.Close()
				if resp.StatusCode != 400 {
					t.Fatalf("slow authenticated body gave %d", resp.StatusCode)
				}
			}
			h.draftBodySlots <- struct{}{}
			defer func() { <-h.draftBodySlots }()
			if got := request("POST", path, draftToken, "{}"); got != 429 {
				t.Fatalf("draft capacity: %d", got)
			}
			if got := request("POST", path, adminToken, "{}"); got != 204 {
				t.Fatalf("draft saturation blocked admin: %d", got)
			}
			if got := request("GET", "/v1/workers", draftToken, ""); got != 204 {
				t.Fatalf("draft saturation blocked read: %d", got)
			}
		})
	}
}
