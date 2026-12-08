package tgproxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

var errTooLarge = errors.New("слишком большое сообщение WebSocket")

// rootCAs — подмена корневых сертификатов для тестов.
var rootCAs *x509.CertPool

// wsConn — минимальный клиент WebSocket: только двоичные сообщения, чего хватает MTProto.
// raw — на том конце не сервер Telegram, а ретранслятор в TCP (Cloudflare Worker): границы
// сообщений ему безразличны, поэтому пакеты MTProto не нужно раскладывать по кадрам.
type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	raw       bool
	viaWorker bool   // соединение прошло через Cloudflare Worker пользователя
	viaCF     bool   // через общий домен Cloudflare
	host      string // домен, к которому открыт WebSocket
	cfBase    string // общий домен Cloudflare, если соединение через него
	// closeReason — причина из кадра закрытия, если сервер её прислал; closeCode — его код
	// (1000 — обычное закрытие, 1011 — у воркера что-то сломалось).
	closeReason string
	closeCode   uint16
	wmu         sync.Mutex
	// lastRecv — когда пришёл последний кадр, любой (и pong): по нему сторож соединений
	// с воркером видит, что соединение живо.
	lastRecv atomic.Int64
	// Обрыв посреди передачи (usage.go): recvBytes — сколько данных пришло, closed — соединение
	// закрыли мы сами, onCut — кому сообщить; вызывается не больше раза.
	recvBytes atomic.Int64
	closed    atomic.Bool
	onCut     func()
	cutOnce   sync.Once
}

// ended разбирает, чем кончилось чтение: соединение через воркер закрылось без кадра закрытия,
// пока шли данные, — это обрыв со стороны Cloudflare, а не конец передачи.
func (w *wsConn) ended() {
	if w.onCut == nil || w.closed.Load() || w.closeCode != 0 || w.recvBytes.Load() < cutMinBytes {
		return
	}
	if time.Since(time.Unix(0, w.lastRecv.Load())) > cutActive {
		return // молчало и закрылось: простой, а не обрыв передачи
	}
	w.cutOnce.Do(w.onCut)
}

// statusError — сервер ответил не переходом на WebSocket.
type statusError struct {
	code       int
	location   string
	platform   string // FI Worker response classification, if present
	retryAfter string
	body       string // начало ответа: по нему видно, кто отказал — воркер или сам Cloudflare
}

func (e *statusError) Error() string {
	switch {
	case e.location != "":
		return fmt.Sprintf("HTTP %d → %s", e.code, e.location)
	case e.cfCode() != 0:
		return fmt.Sprintf("HTTP %d (Cloudflare, ошибка %d)", e.code, e.cfCode())
	case e.fromEdge():
		return fmt.Sprintf("HTTP %d (отказал Cloudflare, а не воркер)", e.code)
	}
	return fmt.Sprintf("HTTP %d", e.code)
}

var cfErrorCode = regexp.MustCompile(`(?i)error code: (\d{3,4})`)

// cfCode — номер ошибки Cloudflare из ответа «error code: 1034»; 0 — его нет.
func (e *statusError) cfCode() int {
	if m := cfErrorCode.FindStringSubmatch(e.body); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// fromEdge — отказал сам Cloudflare, до воркера запрос не дошёл. Воркер FI отвечает простым
// текстом, а Cloudflare — строкой «error code: 1034» или страницей HTML («403 Forbidden»): так
// отвечают его адреса, которым запрещено обслуживать чужие сайты (2026-11-11: 172.65.50.139,
// 104.16.123.96, 141.101.90.17, 172.64.32.17).
func (e *statusError) fromEdge() bool {
	b := strings.ToLower(e.body)
	return e.cfCode() != 0 || strings.Contains(b, "<html") || strings.Contains(b, "<!doctype")
}

// wsLocalAddr — с какого адреса выходить; задаётся только в живых проверках мимо VPN.
var wsLocalAddr net.Addr

// dialWS открывает wss://host/path, подключаясь к addr. Сертификат проверяется по host,
// поэтому подключение к адресу напрямую не ослабляет защиту.
func dialWS(ctx context.Context, addr, host, path string) (*wsConn, error) {
	d := net.Dialer{LocalAddr: wsLocalAddr}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	conn := tls.Client(raw, &tls.Config{ServerName: host, NextProtos: []string{"http/1.1"}, RootCAs: rootCAs})
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}

	nonce := make([]byte, 16)
	rand.Read(nonce)
	key := base64.StdEncoding.EncodeToString(nonce)
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: binary\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		conn.Close()
		return nil, &statusError{
			code: resp.StatusCode, location: resp.Header.Get("Location"),
			platform: resp.Header.Get("X-FI-Upstream"), retryAfter: resp.Header.Get("Retry-After"), body: string(body),
		}
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		conn.Close()
		return nil, errors.New("сервер WebSocket ответил неверным ключом")
	}
	if !stop() || ctx.Err() != nil {
		conn.Close()
		return nil, ctx.Err()
	}
	conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: br, host: host}, nil
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func (w *wsConn) framed() bool { return !w.raw }

func (w *wsConn) send(p []byte) error { return w.writeFrame(opBinary, p) }

// writeFrame пишет один кадр; клиент обязан маскировать данные.
func (w *wsConn) writeFrame(op byte, p []byte) error {
	var header [14]byte
	header[0] = 0x80 | op
	n := 2
	switch l := len(p); {
	case l < 126:
		header[1] = 0x80 | byte(l)
	case l < 1<<16:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:], uint16(l))
		n = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:], uint64(l))
		n = 10
	}
	mask := header[n : n+4]
	rand.Read(mask)
	n += 4

	frame := make([]byte, n+len(p))
	copy(frame, header[:n])
	for i, b := range p {
		frame[n+i] = b ^ mask[i%4]
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	_, err := w.conn.Write(frame)
	return err
}

// recv возвращает следующее сообщение; на ping отвечает сам, закрытие даёт io.EOF.
func (w *wsConn) recv() ([]byte, error) {
	var msg []byte
	for {
		fin, op, payload, err := w.readFrame()
		if err != nil {
			w.ended()
			return nil, err
		}
		switch op {
		case opClose:
			if len(payload) >= 2 { // код и причина: воркер так сообщает, почему оборвал соединение
				w.closeCode = binary.BigEndian.Uint16(payload)
				w.closeReason = string(payload[2:])
			}
			w.writeFrame(opClose, payload[:min(2, len(payload))])
			return nil, io.EOF
		case opPing:
			if err := w.writeFrame(opPong, payload); err != nil {
				return nil, err
			}
		case opPong:
		case opContinuation, opText, opBinary:
			if fin && msg == nil {
				return payload, nil
			}
			msg = append(msg, payload...)
			if len(msg) > maxPacket {
				return nil, errTooLarge
			}
			if fin {
				return msg, nil
			}
		}
	}
}

func (w *wsConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(w.br, h[:]); err != nil {
		return
	}
	w.lastRecv.Store(time.Now().UnixNano())
	fin, op = h[0]&0x80 != 0, h[0]&0x0F
	length := uint64(h[1] & 0x7F)
	switch length {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(w.br, b[:]); err != nil {
			return
		}
		length = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(w.br, b[:]); err != nil {
			return
		}
		length = binary.BigEndian.Uint64(b[:])
	}
	if length > maxPacket {
		err = errTooLarge
		return
	}
	var mask [4]byte
	masked := h[1]&0x80 != 0
	if masked {
		if _, err = io.ReadFull(w.br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(w.br, payload); err != nil {
		return
	}
	w.recvBytes.Add(int64(length))
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return
}

// alive проверяет простаивающее соединение, не забирая из него данных. Сервер ничего не шлёт
// первым, поэтому и закрытие, и любые пришедшие байты значат, что брать соединение нельзя.
func (w *wsConn) alive() bool {
	if w.br.Buffered() > 0 {
		return false
	}
	w.conn.SetReadDeadline(time.Now().Add(time.Millisecond))
	_, err := w.br.Peek(1)
	w.conn.SetReadDeadline(time.Time{})
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (w *wsConn) close() {
	if w.closed.Swap(true) {
		return
	}
	w.conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
	w.writeFrame(opClose, nil)
	w.conn.Close()
}
