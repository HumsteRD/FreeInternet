package tgproxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"fi/internal/probe"
)

func TestDiscordMediaCDNFallback(t *testing.T) {
	var calls []string
	p := &WebProxy{
		Server: &Server{LookupIPs: func(_ context.Context, host string) []string {
			if host != discordCDN {
				t.Errorf("unexpected lookup %s", host)
			}
			return []string{"127.0.0.1", "192.0.2.1", "192.0.2.2"}
		}},
		dialDirect: func(_ context.Context, addr string) (net.Conn, error) {
			calls = append(calls, addr)
			if addr != "192.0.2.2:443" {
				return nil, errors.New("unreachable")
			}
			return echoUpstream("cdn:"), nil
		},
	}
	host := "media.discordapp.net"
	// Dial synchronously so the test can inspect both attempts without sharing state.
	for i := 0; i < 2; i++ {
		conn, err := p.dialDiscord(context.Background(), host)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	want := []string{host + ":443", "192.0.2.1:443", "192.0.2.2:443", "192.0.2.1:443", "192.0.2.2:443"}
	if !slices.Equal(calls, want) {
		t.Fatalf("attempts %v", calls)
	}
	p.NetworkChanged()
	if p.directBlocked(host) {
		t.Fatal("previous network cached")
	}

	server := httptest.NewServer(p)
	defer server.Close()
	if code, got := tunnel(t, server, host+":443"); code != 200 || got != "cdn:ping" {
		t.Fatalf("CONNECT: %d %q", code, got)
	}
	if code, _ := tunnel(t, server, "other."+host+":443"); code != http.StatusForbidden {
		t.Fatal("proxy accepted an unrelated hostname")
	}
	pac := PAC("127.0.0.1:1454", p.pacSites(), "")
	if !strings.Contains(pac, "if (host == \""+host+"\")") {
		t.Fatal("Discord missing from sites PAC")
	}
}

// FI_DISCORD_TEST_IP binds only the upstream connection to a chosen local
// interface, leaving the user's VPN, Discord session and system proxy untouched.
func TestLiveDiscordMediaThroughFI(t *testing.T) {
	addr := os.Getenv("FI_DISCORD_TEST_IP")
	if addr == "" {
		t.Skip("set FI_DISCORD_TEST_IP to a local IPv4 address")
	}
	ip := net.ParseIP(addr)
	if ip.To4() == nil {
		t.Fatal("invalid bind address")
	}
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: ip}}
	p := &WebProxy{Server: &Server{}, dialDirect: func(ctx context.Context, dst string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", dst)
	}}
	server := httptest.NewServer(p)
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	checker := probe.New()
	checker.Retries = 0
	checker.DiscordImages = &http.Client{Transport: transport, Timeout: 15 * time.Second}
	for _, target := range probe.DefaultTargets() {
		if target.Group != "discord" || target.Kind != probe.KindImage {
			continue
		}
		result := checker.Check(context.Background(), target)
		t.Logf("%s: %s HTTP %d, %d bytes, TLS %s", target.Host, result.Status, result.HTTPCode, result.Bytes, result.TLSVersion)
		if result.Status != probe.OK || result.Bytes == 0 || result.TLSVersion == "" {
			t.Errorf("%s: %s", target.Host, result.Detail)
		}
	}
}
