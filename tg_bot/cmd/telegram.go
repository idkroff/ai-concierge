package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"
)

// The tunnel only forwards TCP. net/http still authenticates api.telegram.org
// with normal system roots and SNI derived from the unmodified request URL.
func telegramClient(port string, proxy *url.URL) *http.Client {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	client.Transport = tr
	if proxy != nil {
		selectProxy := http.ProxyURL(proxy)
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			if req.URL.Scheme != "https" || req.URL.Host != "api.telegram.org" && req.URL.Host != "api.telegram.org:443" {
				return nil, errors.New("unexpected Telegram proxy destination")
			}
			return selectProxy(req)
		}
		return client
	}
	if port == "" {
		return client
	}
	d := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = tunnelDial(port, d.DialContext)
	return client
}

type dialContext func(context.Context, string, string) (net.Conn, error)

func tunnelDial(port string, dial dialContext) dialContext {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "api.telegram.org:443" || network != "tcp" {
			return nil, errors.New("unexpected Telegram tunnel destination")
		}
		return dial(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	}
}
