package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"tg_bot/config"
)

func TestTelegramTunnel(t *testing.T) {
	c := telegramClient("18443", nil)
	tr := c.Transport.(*http.Transport)
	if tr.Proxy != nil || tr.DialTLSContext != nil || tr.DialTLS != nil {
		t.Fatal("unexpected proxy or custom TLS dialer")
	}
	if tls := tr.TLSClientConfig; tls != nil && (tls.InsecureSkipVerify || tls.ServerName != "" || tls.RootCAs != nil) {
		t.Fatal("TLS verification changed")
	}
	hit := false
	sentinel := errors.New("intercepted")
	dial := tunnelDial("18443", func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "127.0.0.1:18443" || network != "tcp" {
			t.Fatal(addr, network)
		}
		hit = true
		return nil, sentinel
	})
	for _, blocked := range []string{"api.telegram.org:80", "evil.api.telegram.org:443", "127.0.0.1:443", "api.telegram.org.:443"} {
		if _, err := dial(t.Context(), "tcp", blocked); err == nil || hit {
			t.Fatal("accepted", blocked)
		}
	}
	if _, err := dial(t.Context(), "tcp", "api.telegram.org:443"); !errors.Is(err, sentinel) || !hit {
		t.Fatal("tunnel not used")
	}
	if c.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("redirect enabled")
	}
}

func TestTelegramTunnelConfiguration(t *testing.T) {
	for _, key := range []string{"BOT_TOKEN", "YDB_DSN", "CALLER_AUTH_TOKEN"} {
		t.Setenv(key, "fake")
	}
	for _, key := range []string{"TELEGRAM_PROXY_URL", "TELEGRAM_API_URL", "BOT_ALLOWED_USERS", "BOT_ADMIN_USERS", "CALLER_SERVICE_URL"} {
		t.Setenv(key, "")
	}
	t.Setenv("MEMORY_ENABLED", "false")
	for _, bad := range []string{"0", "-1", "18443:443", "65536", " 80", "0001", "443 "} {
		t.Setenv("TELEGRAM_LOCAL_PORT", bad)
		if _, err := config.Load(); err == nil {
			t.Fatal("accepted invalid port", bad)
		}
	}
	t.Setenv("TELEGRAM_LOCAL_PORT", "18443")
	cfg, err := config.Load()
	if err != nil || cfg.TelegramLocalPort != "18443" || cfg.TelegramAPIURL != "" {
		t.Fatal("valid tunnel rejected", err)
	}
	t.Setenv("TELEGRAM_API_URL", "https://api.telegram.org")
	if _, err = config.Load(); err == nil {
		t.Fatal("allowed URL override with tunnel")
	}
}

func TestTelegramProxyConfiguration(t *testing.T) {
	for _, key := range []string{"BOT_TOKEN", "YDB_DSN", "CALLER_AUTH_TOKEN"} {
		t.Setenv(key, "fake")
	}
	for _, key := range []string{"TELEGRAM_API_URL", "TELEGRAM_LOCAL_PORT", "BOT_ALLOWED_USERS", "BOT_ADMIN_USERS", "CALLER_SERVICE_URL"} {
		t.Setenv(key, "")
	}
	t.Setenv("MEMORY_ENABLED", "false")
	const proxy = "http://test:unpublished@127.0.0.1:8080"
	t.Setenv("TELEGRAM_PROXY_URL", proxy)
	cfg, err := config.Load()
	if err != nil || cfg.TelegramProxyURL == nil {
		t.Fatal("valid proxy rejected")
	}
	client := telegramClient("", cfg.TelegramProxyURL)
	tr := client.Transport.(*http.Transport)
	if tr == http.DefaultTransport || tr.Proxy == nil || tr.DialTLSContext != nil || tr.DialTLS != nil {
		t.Fatal("incorrect proxy isolation")
	}
	if tls := tr.TLSClientConfig; tls != nil && (tls.InsecureSkipVerify || tls.ServerName != "" || tls.RootCAs != nil) {
		t.Fatal("TLS changed")
	}
	req, _ := http.NewRequest("GET", "https://api.telegram.org/bottest/getMe", nil)
	route, err := tr.Proxy(req)
	if err != nil || route == nil || route.String() != proxy {
		t.Fatal("proxy credentials were not passed to transport")
	}
	if client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("redirect enabled")
	}
	for _, url := range []string{"http://api.telegram.org", "https://example.com", "https://api.telegram.org:8443"} {
		req, _ := http.NewRequest("GET", url, nil)
		if _, err := tr.Proxy(req); err == nil {
			t.Fatal("unexpected proxy origin")
		}
	}
	for _, key := range []string{"TELEGRAM_LOCAL_PORT", "TELEGRAM_API_URL"} {
		t.Setenv(key, "18443")
		if _, err = config.Load(); err == nil || strings.Contains(err.Error(), "unpublished") {
			t.Fatal("proxy conflict or credentials exposed")
		}
		t.Setenv(key, "")
	}
	for _, bad := range []string{"ftp://test:unpublished@localhost:80", "http://test:unpublished@localhost:65536", "http://test:unpublished@localhost:bad", "http://test:unpublished@localhost:8080/log", "http://test:unpublished@:8080"} {
		t.Setenv("TELEGRAM_PROXY_URL", bad)
		if _, err = config.Load(); err == nil || strings.Contains(err.Error(), "unpublished") {
			t.Fatal("malformed proxy accepted or credentials exposed")
		}
	}
}

func TestTelegramProxyUsesConnectWithoutLeakingTargetPath(t *testing.T) {
	proxy, _ := url.Parse("http://user:dummy@127.0.0.1:8080")
	client := telegramClient("", proxy)
	tr := client.Transport.(*http.Transport)
	arrived := make(chan *http.Request, 1)
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != "127.0.0.1:8080" {
			return nil, errors.New("bad route")
		}
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			req, _ := http.ReadRequest(bufio.NewReader(b))
			arrived <- req
			fmt.Fprint(b, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
		}()
		return a, nil
	}
	if _, err := client.Get("https://api.telegram.org/bottest/getMe"); err == nil {
		t.Fatal("proxy failure ignored")
	}
	select {
	case req := <-arrived:
		if req == nil || req.Method != "CONNECT" || req.RequestURI != "api.telegram.org:443" || req.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:dummy")) {
			t.Fatal("not a standard authenticated CONNECT")
		}
	case <-time.After(time.Second):
		t.Fatal("proxy did not receive CONNECT")
	}
}
