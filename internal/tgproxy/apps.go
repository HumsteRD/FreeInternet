package tgproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Программы через Cloudflare. Сайты через воркер FI ведёт по списку, а программе список не
// задашь: она ходит на свои адреса, и какие из них закрыты для России, заранее не известно.
// Поэтому программу FI запускает с указанием прокси, и всё, что она через него открывает, идёт
// через воркер — с не российского IP. Работает с программами, которые умеют ходить через прокси:
// браузеры и всё на Chromium и Electron (Discord, лаунчеры), утилиты, читающие HTTPS_PROXY.
// Игры и звонки ходят по UDP мимо прокси — их так не провести.

// AppProxy — локальный HTTP-прокси, который ведёт через воркер любые соединения.
type AppProxy struct {
	Addr   string
	Server *Server
	Media  *WebProxy // Shares the browser proxy's Discord route cache when available.

	// dial подменяется в тестах.
	dial func(ctx context.Context, host string, port int) (net.Conn, error)

	mu        sync.Mutex
	listening bool
	stats     AppProxyStats
}

// AppProxyStats — что прошло через прокси программ с его запуска.
type AppProxyStats struct {
	Listening bool      `json:"listening"`
	Conns     int       `json:"conns"`                // Connections that received an upstream response.
	Direct    int       `json:"direct,omitempty"`     // Of those, connections that did not use the Worker.
	Local     int       `json:"local,omitempty"`      // Of Direct, connections to this computer or LAN.
	Failed    int       `json:"failed"`               // Failures before an upstream response.
	LastUsed  time.Time `json:"last_used,omitzero"`   // когда программа обращалась последний раз
	LastError string    `json:"last_error,omitempty"` // почему не открылось последнее
}

type appRoute uint8

const (
	appWorker appRoute = iota
	appDirect
	appLocal
)

// Stats — снимок счётчиков.
func (p *AppProxy) Stats() AppProxyStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stats
	st.Listening = p.listening
	return st
}

// ListenAndServe принимает соединения программ, пока не отменён ctx.
func (p *AppProxy) ListenAndServe(ctx context.Context) error {
	l, err := net.Listen("tcp", p.Addr)
	if err != nil {
		return fmt.Errorf("адрес %s занят: %w", p.Addr, err)
	}
	return p.Serve(ctx, l)
}

// Serve takes ownership of an already bound listener and stops serving when ctx is canceled.
func (p *AppProxy) Serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	defer stop()
	p.setListening(true)
	defer p.setListening(false)
	if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) &&
		!(ctx.Err() != nil && errors.Is(err, net.ErrClosed)) {
		return err
	}
	return nil
}

func (p *AppProxy) setListening(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listening = on
}

func (p *AppProxy) note(ctx context.Context, route appRoute, destination string, err error) {
	if err != nil && ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.LastUsed = time.Now()
	if err != nil {
		p.stats.Failed++
		p.stats.LastError = fmt.Sprintf("%s: %v", destination, err)
		return
	}
	p.stats.Conns++
	if route != appWorker {
		p.stats.Direct++
	}
	if route == appLocal {
		p.stats.Local++
	}
}

func (p *AppProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodConnect:
		p.connect(w, r)
	case r.URL.IsAbs() && r.URL.Scheme == "http":
		p.forward(w, r)
	default:
		http.Error(w, "FI: это прокси для программ — нужен запрос CONNECT или адрес http://", http.StatusBadRequest)
	}
}

// connect открывает туннель до host:port — так программы ходят по HTTPS.
func (p *AppProxy) connect(w http.ResponseWriter, r *http.Request) {
	host, portText, err := net.SplitHostPort(r.Host)
	port, perr := strconv.Atoi(portText)
	if err != nil || perr != nil || port < 1 || port > 65535 {
		http.Error(w, "FI: непонятный адрес "+r.Host, http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	destination := net.JoinHostPort(host, portText)
	upstream, route, err := p.open(ctx, host, port)
	if err != nil {
		p.note(ctx, route, destination, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	client, buf, err := hijack(w)
	if err != nil {
		return
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	relay(client, buf, &appTunnel{
		Conn: upstream,
		firstResponse: func(err error) {
			p.note(ctx, route, destination, err)
		},
	})
}

// appTunnel reports the first upstream read. A successful WebSocket upgrade
// alone does not establish that the Worker can reach the destination.
type appTunnel struct {
	net.Conn
	firstResponse func(error)
}

func (c *appTunnel) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.firstResponse != nil {
		switch {
		case n > 0:
			c.firstResponse(nil)
			c.firstResponse = nil
		case err != nil:
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				c.firstResponse(err)
			}
			c.firstResponse = nil
		}
	}
	return n, err
}

// forward пересылает обычный запрос http:// — так ходят проверки обновлений и старые программы.
// Ответив, соединение закрывается: следующий запрос программы может быть уже к другому сайту.
func (p *AppProxy) forward(w http.ResponseWriter, r *http.Request) {
	host, port := r.URL.Hostname(), 80
	if text := r.URL.Port(); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 1 || n > 65535 {
			http.Error(w, "FI: непонятный адрес "+r.URL.Host, http.StatusBadRequest)
			return
		}
		port = n
	}
	ctx := r.Context()
	destination := net.JoinHostPort(host, strconv.Itoa(port))
	upstream, route, err := p.open(ctx, host, port)
	if err != nil {
		p.note(ctx, route, destination, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	stop := context.AfterFunc(ctx, func() { upstream.Close() })
	defer stop()
	for _, h := range []string{"Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate"} {
		r.Header.Del(h)
	}
	r.Header.Set("Connection", "close")
	r.Close = true
	if err := r.Write(upstream); err != nil { // пишет запрос в виде «GET /путь» с заголовком Host
		p.note(ctx, route, destination, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	upstream.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(upstream), r)
	if err != nil {
		p.note(ctx, route, destination, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	upstream.SetReadDeadline(time.Time{})
	p.note(ctx, route, destination, nil)
	defer resp.Body.Close()
	for name, values := range resp.Header {
		for _, v := range values {
			w.Header().Add(name, v)
		}
	}
	w.Header().Set("Connection", "close")
	w.WriteHeader(resp.StatusCode)
	// Ответ отдаётся по мере прихода: это может быть долгая загрузка или поток событий.
	flusher := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}

// open подключается к адресу: свой компьютер и домашняя сеть — напрямую (воркеру до них не
// достать), всё остальное — через воркер. Сайт, который сам стоит за Cloudflare, воркер открыть
// не может: к нему программа идёт напрямую, через обход, — иначе она бы просто не работала.
func (p *AppProxy) open(ctx context.Context, host string, port int) (net.Conn, appRoute, error) {
	if localTarget(host) {
		d := net.Dialer{Timeout: dialTimeout}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		return conn, appLocal, err
	}
	if p.dial != nil && p.Server == nil {
		conn, err := p.dial(ctx, host, port)
		return conn, appWorker, err
	}
	if p.Server == nil || p.Server.Worker == "" {
		return nil, appWorker, errNoWorker
	}
	// With TCP confirmation, the Worker can resolve its own destination. Older
	// versions still need the DNS precheck because their failure arrives after CONNECT.
	cantReach := IsCloudflareIP(net.ParseIP(hostKey(host)))
	if p.Server.workerVersion.Load() < workerVersionReady && !cantReach {
		cantReach = p.Server.WorkerCantReach(ctx, host, port)
	}
	if !cantReach {
		dial := p.Server.dialWorkerTCP
		if p.dial != nil {
			dial = p.dial
		}
		conn, err := dial(ctx, host, port)
		if !errors.Is(err, ErrBehindCloudflare) && !errors.Is(err, errWorkerRefused) {
			return conn, appWorker, err
		}
	}
	if port == 443 && isDiscordMedia(host) && p.Media != nil {
		conn, err := p.Media.dialDiscord(ctx, hostKey(host))
		return conn, appDirect, err
	}
	conn, err := p.Server.directTCP(ctx, host, port)
	return conn, appDirect, err
}

// localTarget — адрес этого компьютера или домашней сети.
func localTarget(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified())
}

func hijack(w http.ResponseWriter) (net.Conn, *bufio.Reader, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "нет перехвата соединения", http.StatusInternalServerError)
		return nil, nil, errors.New("нет перехвата соединения")
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	return conn, buf.Reader, nil
}
