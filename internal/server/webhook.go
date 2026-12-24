package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

type Hook struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}
type Delivery struct {
	ID        string         `json:"id"`
	HookID    string         `json:"hook_id"`
	Event     protocol.Event `json:"event"`
	Attempts  int            `json:"attempts"`
	Next      time.Time      `json:"next"`
	Delivered bool           `json:"delivered"`
	Error     string         `json:"error,omitempty"`
}

type DeliveryStatus struct {
	ID        string    `json:"id"`
	HookID    string    `json:"hook_id"`
	Attempts  int       `json:"attempts"`
	Next      time.Time `json:"next"`
	Delivered bool      `json:"delivered"`
	Error     string    `json:"error,omitempty"`
}

func validHook(h Hook) bool {
	u, e := url.Parse(h.URL)
	return e == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && len(h.Secret) >= 32 && h.ID != ""
}
func (c *Core) saveHook(ctx context.Context, h Hook) error {
	if !validHook(h) {
		return problem("invalid", "HTTPS URL, ID and secret of at least 32 bytes required")
	}
	return c.db.Update(ctx, func(t *store.Tx) error { return t.Put("hooks", h.ID, h) })
}

var forbiddenPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range forbiddenPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
func hookClient() *http.Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, e := net.SplitHostPort(address)
		if e != nil {
			return nil, e
		}
		ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if e != nil {
			return nil, e
		}
		for _, ip := range ips {
			if !publicIP(ip) {
				return nil, fmt.Errorf("non-public webhook address")
			}
		}
		dial := net.Dialer{Timeout: 5 * time.Second}
		for _, ip := range ips {
			conn, e := dial.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if e == nil {
				return conn, nil
			}
		}
		return nil, fmt.Errorf("unable to dial webhook")
	}}
	return &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func (c *Core) Deliver(ctx context.Context) {
	client := hookClient()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			_ = c.Sweep(ctx)
			c.deliverBatch(ctx, client)
		}
	}
}
func (c *Core) deliverBatch(ctx context.Context, client *http.Client) {
	var items []Delivery
	if c.db.Update(ctx, func(t *store.Tx) error { var e error; items, e = store.List[Delivery](t, "outbox"); return e }) != nil {
		return
	}
	count := 0
	for _, item := range items {
		if item.Delivered || c.now().Before(item.Next) {
			continue
		}
		if count >= 10 {
			return
		}
		count++
		var hook Hook
		err := c.db.Update(ctx, func(t *store.Tx) error { return t.Get("hooks", item.HookID, &hook) })
		if err == nil {
			err = sendHook(ctx, client, hook, item.Event)
		}
		item.Attempts++
		item.Delivered = err == nil
		if err != nil {
			item.Error = err.Error()
			n := item.Attempts
			if n > 10 {
				n = 10
			}
			item.Next = c.now().Add(time.Duration(1<<n) * time.Second)
		} else {
			item.Error = ""
		}
		_ = c.db.Update(ctx, func(t *store.Tx) error { return t.Put("outbox", item.ID, item) })
	}
}
func sendHook(ctx context.Context, client *http.Client, h Hook, event protocol.Event) error {
	if !validHook(h) {
		return fmt.Errorf("invalid webhook")
	}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	now := fmt.Sprint(time.Now().Unix())
	mac := hmac.New(sha256.New, []byte(h.Secret))
	mac.Write([]byte(now + "."))
	mac.Write(body)
	req, err := http.NewRequestWithContext(ctx, "POST", h.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Strandock-Event-ID", event.ID)
	req.Header.Set("X-Strandock-Timestamp", now)
	req.Header.Set("X-Strandock-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook delivery failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook HTTP %d", resp.StatusCode)
	}
	return nil
}
func (c *Core) deliveryStatus(ctx context.Context, thread string) ([]Delivery, error) {
	var out = []Delivery{}
	e := c.db.Update(ctx, func(t *store.Tx) error {
		ds, e := store.List[Delivery](t, "outbox")
		if e != nil {
			return e
		}
		for _, d := range ds {
			if thread == "" || strings.EqualFold(d.Event.ThreadID, thread) {
				out = append(out, d)
			}
		}
		return nil
	})
	return out, e
}
