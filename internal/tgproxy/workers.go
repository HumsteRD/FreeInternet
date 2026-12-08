package tgproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
)

const MaxWorkerBackups = 3

var errWorkerUnavailable = errors.New("адрес воркера недоступен")

// SetWorkerBackups updates the order for new connections without closing active tunnels.
func (s *Server) SetWorkerBackups(backups []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workerBackups = nil
	for _, value := range backups {
		host, err := NormalizeWorker(value)
		if err == nil && host != "" && host != s.Worker && !slices.Contains(s.workerBackups, host) {
			s.workerBackups = append(s.workerBackups, host)
			if len(s.workerBackups) == MaxWorkerBackups {
				break
			}
		}
	}
}

func (s *Server) privateWorkerHosts() []string {
	if s.Worker == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{s.Worker}, s.workerBackups...)
}

func (s *Server) tryPrivateWorkers(ctx context.Context, backups bool, dial func(context.Context, string) (*wsConn, error)) (*wsConn, error) {
	hosts := s.privateWorkerHosts()
	if len(hosts) == 0 {
		return nil, errNoWorker
	}
	if !backups {
		hosts = hosts[:1]
	}
	var failures []error
	for _, host := range hosts {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Workers under a single account share the daily limit.
		if s.workerLimited() {
			return nil, s.limitError()
		}
		if len(hosts) > 1 && s.coolingDown("private-worker@"+host) {
			continue
		}
		attempt, cancel := ctx, func() {}
		if len(hosts) > 1 {
			attempt, cancel = context.WithTimeout(ctx, dialTimeout)
		}
		ws, err := dial(attempt, host)
		cancel()
		if ctx.Err() != nil {
			if ws != nil {
				ws.close()
			}
			return nil, ctx.Err()
		}
		if err == nil {
			return ws, nil
		}
		if !errors.Is(err, errWorkerUnavailable) && !errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if len(hosts) > 1 {
			s.markFailed("private-worker@" + host)
		}
		failures = append(failures, fmt.Errorf("%s: %w", host, err))
	}
	if len(failures) == 0 {
		return nil, fmt.Errorf("%w: все настроенные адреса на паузе после ошибок", errWorkerUnavailable)
	}
	return nil, errors.Join(failures...)
}

func (s *Server) dialPrivateWorker(ctx context.Context, worker, path string) (*wsConn, error) {
	var fast []string
	if worker == s.Worker {
		fast = s.edges(worker)
	}
	var failures []error
	for _, ip := range s.cfAddrs(ctx, worker, fast) {
		key := "worker@" + worker + "@" + ip
		if s.coolingDown(key) {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, dialTimeout)
		ws, err := dialWS(attempt, net.JoinHostPort(ip, workerPort), worker, path)
		cancel()
		if s.noteWorkerDial(err) {
			return nil, s.limitError()
		}
		if err == nil {
			return ws, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var status *statusError
		if errors.As(err, &status) && (!status.fromEdge() || status.code == http.StatusTooManyRequests || status.cfCode() == 1015) {
			return nil, err
		}
		if worker != s.Worker || !s.dropEdge(ip, err) {
			s.markFailed(key)
		}
		failures = append(failures, fmt.Errorf("%s: %w", ip, err))
	}
	if len(failures) != 0 {
		return nil, fmt.Errorf("%w: %w", errWorkerUnavailable, errors.Join(failures...))
	}
	return nil, errWorkerUnavailable
}
