package server

import (
	"bufio"
	"context"
	"fmt"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
