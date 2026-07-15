package health

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandlerReportsFailedCheck(t *testing.T) {
	t.Parallel()
	m := New("test", time.Minute, time.Second, Check{Name: "dependency", Run: func(context.Context) error {
		return errors.New("down")
	}})
	recorder := httptest.NewRecorder()
	m.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestHeartbeat(t *testing.T) {
	t.Parallel()
	m := New("test", time.Second, time.Second)
	if err := m.HeartbeatCheck(time.Minute).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestChecksRunConcurrently(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	slow := func(context.Context) error {
		entered <- struct{}{}
		<-release
		return nil
	}
	m := New("test", time.Second, time.Second,
		Check{Name: "one", Run: slow},
		Check{Name: "two", Run: slow},
	)
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		m.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		close(done)
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			close(release)
			<-done
			t.Fatal("checks did not enter concurrently")
		}
	}
	close(release)
	<-done
}
