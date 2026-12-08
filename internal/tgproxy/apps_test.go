package tgproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestAppProxy: программа, запущенная через FI, ходит на любые сайты — и всё идёт через воркер.
func TestAppProxy(t *testing.T) {
	var dialed []string
	p := &AppProxy{
		dial: func(_ context.Context, host string, port int) (net.Conn, error) {
			dialed = append(dialed, fmt.Sprintf("%s:%d", host, port))
			if host == "closed.example" {
				return nil, errors.New("воркер не смог подключиться")
			}
			if port == 80 { // обычный HTTP: «сайт» отвечает на запрос
				ours, theirs := net.Pipe()
				go func() {
					defer theirs.Close()
					req, err := http.ReadRequest(bufio.NewReader(theirs))
					if err != nil {
						return
					}
					body := "путь " + req.URL.RequestURI() + ", сайт " + req.Host + ", прокси-заголовок " + req.Header.Get("Proxy-Connection")
					fmt.Fprintf(theirs, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nX-Site: yes\r\n\r\n%s", len(body), body)
				}()
				return ours, nil
			}
			return echoUpstream("worker:"), nil
		},
	}
	srv := httptest.NewServer(p)
	defer srv.Close()

	// HTTPS: туннель к любому сайту и любому порту.
	if code, got := tunnel(t, srv, "api.example.org:443"); code != 200 || got != "worker:ping" {
		t.Fatalf("туннель: %d %q", code, got)
	}
	if code, got := tunnel(t, srv, "game.example.org:8443"); code != 200 || got != "worker:ping" {
		t.Fatalf("туннель на другой порт: %d %q", code, got)
	}
	if code, _ := tunnel(t, srv, "closed.example:443"); code != http.StatusBadGateway {
		t.Fatalf("сайт не открылся: %d, ждали 502", code)
	}

	// Обычный HTTP: запрос пересылается сайту без заголовков прокси.
	proxyURL, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	req, _ := http.NewRequest(http.MethodGet, "http://update.example.org/check?v=1", nil)
	req.Header.Set("Proxy-Connection", "keep-alive")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Site") != "yes" || string(body) != "путь /check?v=1, сайт update.example.org, прокси-заголовок " {
		t.Fatalf("обычный HTTP: %d %q", resp.StatusCode, body)
	}

	want := []string{"api.example.org:443", "game.example.org:8443", "closed.example:443", "update.example.org:80"}
	if strings.Join(dialed, " ") != strings.Join(want, " ") {
		t.Fatalf("через воркер открыто %v, ждали %v", dialed, want)
	}
	if st := p.Stats(); st.Conns != 3 || st.Failed != 1 || st.LastUsed.IsZero() || !strings.Contains(st.LastError, "не смог") {
		t.Fatalf("счётчики: %+v", st)
	}
}

// TestAppProxyLocalDirect: свой компьютер и домашняя сеть — напрямую: воркеру до них не достать.
func TestAppProxyLocalDirect(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "локальный сервер") }))
	defer local.Close()
	p := &AppProxy{dial: func(context.Context, string, int) (net.Conn, error) {
		return nil, errors.New("локальный адрес ушёл через воркер")
	}}
	srv := httptest.NewServer(p)
	defer srv.Close()
	proxyURL, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(local.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "локальный сервер" {
		t.Fatalf("локальный адрес: %d %q", resp.StatusCode, body)
	}
	if st := p.Stats(); st.Conns != 1 || st.Direct != 1 || st.Local != 1 {
		t.Fatalf("local connection statistics: %+v", st)
	}
	for host, want := range map[string]bool{"localhost": true, "192.168.1.10": true, "10.0.0.5": true, "printer.local": true, "example.com": false, "8.8.8.8": false} {
		if got := localTarget(host); got != want {
			t.Errorf("localTarget(%q) = %v", host, got)
		}
	}
}

func TestAppProxyCompatibleWorkerSkipsDestinationDNS(t *testing.T) {
	var lookups int
	server := &Server{
		Worker: "worker.example.org",
		LookupIPs: func(context.Context, string) []string {
			lookups++
			return nil
		},
	}
	proxy := &AppProxy{Server: server, dial: func(context.Context, string, int) (net.Conn, error) {
		return echoUpstream("worker:"), nil
	}}
	for _, version := range []int{workerVersionReady, workerVersionReady - 1} {
		server.SetWorkerVersion(version)
		conn, route, err := proxy.open(t.Context(), "origin.example.org", 443)
		if err != nil || route != appWorker {
			t.Fatalf("Worker %d: route %v, error %v", version, route, err)
		}
		conn.Close()
		if version == workerVersionReady && lookups != 0 {
			t.Fatal("looked up the origin locally before connecting to Worker")
		}
	}
	if lookups != 1 {
		t.Fatalf("legacy Worker did %d DNS lookups, want 1", lookups)
	}
}

func TestAppProxyClosesTunnelOnStop(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tunnelConn, origin := net.Pipe()
	defer origin.Close()
	p := &AppProxy{dial: func(context.Context, string, int) (net.Conn, error) {
		return tunnelConn, nil
	}}
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, l) }()

	client, err := net.DialTimeout("tcp4", l.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprint(client, "CONNECT example.org:443 HTTP/1.1\r\nHost: example.org:443\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %v, %v", resp, err)
	}
	if st := p.Stats(); st.Conns != 0 || st.Failed != 0 {
		t.Fatalf("CONNECT before the first upstream response: %+v", st)
	}

	cancel()
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("client tunnel remained open after cancellation: %v", err)
	}
	origin.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := origin.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("upstream tunnel remained open after cancellation: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy listener did not stop")
	}
	if st := p.Stats(); st.Conns != 0 || st.Failed != 0 {
		t.Fatalf("canceled tunnel should not count as a response or failure: %+v", st)
	}
}

func TestAppProxyForwardCountsFailureBeforeHeaders(t *testing.T) {
	p := &AppProxy{dial: func(context.Context, string, int) (net.Conn, error) {
		ours, theirs := net.Pipe()
		go func() {
			defer theirs.Close()
			_, _ = http.ReadRequest(bufio.NewReader(theirs))
		}()
		return ours, nil
	}}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://update.example.org/check", nil))
	if st := p.Stats(); w.Code != http.StatusBadGateway || st.Conns != 0 || st.Failed != 1 ||
		!strings.Contains(st.LastError, "update.example.org:80") {
		t.Fatalf("response code %d, statistics %+v", w.Code, st)
	}
}
