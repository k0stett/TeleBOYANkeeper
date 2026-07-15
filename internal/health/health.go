package health

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type Check struct {
	Name string
	Run  func(context.Context) error
}

type checkResult struct {
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
}

type report struct {
	Service   string                 `json:"service"`
	Status    string                 `json:"status"`
	CheckedAt time.Time              `json:"checked_at"`
	Checks    map[string]checkResult `json:"checks"`
}

// Monitor exposes liveness and cached aggregate readiness checks. Expensive
// checks such as Telegram getMe are performed at most once per cache TTL.
type Monitor struct {
	service string
	ttl     time.Duration
	timeout time.Duration
	checks  []Check

	lastHeartbeat atomic.Int64

	mu       sync.Mutex
	cachedAt time.Time
	cached   report
}

func New(service string, ttl, timeout time.Duration, checks ...Check) *Monitor {
	if ttl <= 0 {
		ttl = 20 * time.Second
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	m := &Monitor{service: service, ttl: ttl, timeout: timeout, checks: checks}
	m.Touch()
	return m
}

func (m *Monitor) AddChecks(checks ...Check) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checks = append(m.checks, checks...)
	m.cachedAt = time.Time{}
}

func (m *Monitor) Touch() {
	m.lastHeartbeat.Store(time.Now().UnixNano())
}

func (m *Monitor) HeartbeatCheck(maxAge time.Duration) Check {
	return Check{Name: "worker", Run: func(context.Context) error {
		last := time.Unix(0, m.lastHeartbeat.Load())
		if age := time.Since(last); age > maxAge {
			return fmt.Errorf("worker heartbeat is stale (%s)", age.Round(time.Second))
		}
		return nil
	}}
}

func (m *Monitor) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		rep := m.getReport(r.Context())
		w.Header().Set("Content-Type", "application/json")
		if rep.Status != "ok" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(rep)
	})
	return mux
}

func (m *Monitor) getReport(parent context.Context) report {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.cachedAt.IsZero() && time.Since(m.cachedAt) < m.ttl {
		return m.cached
	}

	rep := report{
		Service:   m.service,
		Status:    "ok",
		CheckedAt: time.Now().UTC(),
		Checks:    make(map[string]checkResult, len(m.checks)),
	}
	type namedResult struct {
		name   string
		result checkResult
	}
	results := make(chan namedResult, len(m.checks))
	for _, check := range m.checks {
		check := check
		go func() {
			started := time.Now()
			ctx, cancel := context.WithTimeout(parent, m.timeout)
			err := check.Run(ctx)
			cancel()
			result := checkResult{OK: err == nil, LatencyMS: time.Since(started).Milliseconds()}
			if err != nil {
				result.Error = err.Error()
			}
			results <- namedResult{name: check.Name, result: result}
		}()
	}
	for range m.checks {
		item := <-results
		if !item.result.OK {
			rep.Status = "unhealthy"
		}
		rep.Checks[item.name] = item.result
	}
	m.cachedAt = time.Now()
	m.cached = rep
	return rep
}

func Serve(ctx context.Context, addr string, handler http.Handler) error {
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	}
}

func CheckURL(ctx context.Context, rawURL string) error {
	client := &http.Client{Timeout: 22 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("health endpoint returned %s", resp.Status)
	}
	return nil
}
