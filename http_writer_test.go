package logger

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestHTTPWriterWriteSuccessDrainsBody 2xx 写入成功且响应体被读尽：
// 两次写只建一条后端连接（连接复用 = Drain 生效；不读尽响应体时
// Go transport 会丢弃连接，每次写都要新建）。
func TestHTTPWriterWriteSuccessDrainsBody(t *testing.T) {
	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// body 小于 Drain 上限 4096：读尽即真正 EOF，连接可复用
		_, _ = w.Write(bytes.Repeat([]byte("x"), 2048))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	hw := newHTTPWriter(srv.URL, 2*time.Second, 0)
	defer hw.Close()

	payload := []byte(`{"level":"info","msg":"hello"}`)
	for i := 0; i < 2; i++ {
		n, err := hw.Write(payload)
		if err != nil || n != len(payload) {
			t.Fatalf("write %d: n=%d err=%v, want %d,nil", i, n, err, len(payload))
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("backend new connections=%d, want 1 (body drained for reuse)", got)
	}
}

// TestHTTPWriterWriteNon2xxError 非 2xx 返回 (0, err)，err 文案带状态码。
func TestHTTPWriterWriteNon2xxError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	hw := newHTTPWriter(srv.URL, 2*time.Second, 0)
	defer hw.Close()

	n, err := hw.Write([]byte("x"))
	if n != 0 {
		t.Fatalf("n=%d, want 0 on non-2xx", n)
	}
	if err == nil || err.Error() != "HTTP 500" {
		t.Fatalf("err=%v, want HTTP 500", err)
	}
}

// TestHTTPWriterRetryThenSuccess 首次 500 触发重试，重试 200 后返回 len(p)。
func TestHTTPWriterRetryThenSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hw := newHTTPWriter(srv.URL, 2*time.Second, 1)
	defer hw.Close()

	payload := []byte("hello")
	n, err := hw.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("n=%d err=%v, want %d,nil after retry", n, err, len(payload))
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("backend calls=%d, want 2 (retry once)", got)
	}
}
