package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"github.com/digitalocean/godo"
	"github.com/gorilla/websocket"
)

type captureSink struct {
	bytes.Buffer
}

func (s *captureSink) WriteLogChunk(chunk interfaces.LogChunk) error {
	_, err := s.Write(chunk.Data)
	return err
}

func TestDOProviderCaptureLogsFetchesHistoricLogs(t *testing.T) {
	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("old\nnew\n"))
	}))
	t.Cleanup(logSrv.Close)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/apps":
			_, _ = w.Write([]byte(`{"apps":[{"id":"app-123","spec":{"name":"bmw-staging"}}]}`))
		case r.URL.Path == "/v2/apps/app-123/logs":
			if r.URL.Query().Get("type") != "RUN" {
				t.Fatalf("type query = %q, want RUN", r.URL.Query().Get("type"))
			}
			if r.URL.Query().Get("component_name") != "api" {
				t.Fatalf("component_name = %q, want api", r.URL.Query().Get("component_name"))
			}
			_, _ = w.Write([]byte(`{"historic_urls":["` + logSrv.URL + `"]}`))
		default:
			t.Fatalf("unexpected API path: %s", r.URL.String())
		}
	}))
	t.Cleanup(apiSrv.Close)

	p := NewDOProvider()
	if err := p.Initialize(context.Background(), map[string]any{"token": "test-token"}); err != nil {
		t.Fatal(err)
	}
	p.client.BaseURL = mustURL(t, apiSrv.URL+"/v2/")

	var sink captureSink
	err := p.CaptureLogs(context.Background(), interfaces.LogCaptureRequest{
		ResourceName:  "bmw-staging",
		ResourceType:  "infra.container_service",
		ComponentName: "api",
		LogType:       "RUN",
		TailLines:     20,
	}, &sink)
	if err != nil {
		t.Fatalf("CaptureLogs: %v", err)
	}
	if sink.String() != "old\nnew\n" {
		t.Fatalf("captured logs = %q", sink.String())
	}
}

func TestDOIaCServerCaptureLogsStreamsChunks(t *testing.T) {
	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("one\ntwo\n"))
	}))
	t.Cleanup(logSrv.Close)

	provider := NewDOProvider()
	provider.client = godo.NewFromToken("test-token")
	server := newDOIaCServer(provider)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/apps":
			_, _ = w.Write([]byte(`{"apps":[{"id":"app-123","spec":{"name":"bmw-staging"}}]}`))
		case strings.HasPrefix(r.URL.Path, "/v2/apps/app-123/logs"):
			_, _ = w.Write([]byte(`{"historic_urls":["` + logSrv.URL + `"]}`))
		default:
			t.Fatalf("unexpected API path: %s", r.URL.String())
		}
	}))
	t.Cleanup(apiSrv.Close)
	provider.client.BaseURL = mustURL(t, apiSrv.URL+"/v2/")

	stream := &fakeLogCaptureStream{}
	err := server.CaptureLogs(&pb.CaptureLogsRequest{
		ResourceName:  "bmw-staging",
		ResourceType:  "infra.container_service",
		LogType:       pb.LogCaptureType_LOG_CAPTURE_TYPE_RUN,
		ComponentName: "api",
		TailLines:     10,
	}, stream)
	if err != nil {
		t.Fatalf("CaptureLogs RPC: %v", err)
	}
	if got := string(stream.buf.Bytes()); got != "one\ntwo\n" {
		t.Fatalf("streamed logs = %q", got)
	}
}

func TestFetchCaptureLogContentDoesNotLeakSignedURLOnFailure(t *testing.T) {
	signedURL := "http://127.0.0.1:1/logs?X-Amz-Signature=secret-token"
	_, err := fetchCaptureLogContent(context.Background(), signedURL, 20)
	if err == nil {
		t.Fatal("expected fetch error")
	}
	msg := err.Error()
	if strings.Contains(msg, "secret-token") || strings.Contains(msg, signedURL) || strings.Contains(msg, "X-Amz-Signature") {
		t.Fatalf("error leaked signed URL material: %q", msg)
	}
	if !strings.Contains(msg, "<redacted-url>") {
		t.Fatalf("error = %q, want redacted URL marker", msg)
	}
}

func TestStreamCaptureLiveURLStreamsMessage(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, fixtureLiveLogFrame("live line\n")); err != nil {
			t.Errorf("write websocket message: %v", err)
		}
		if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); err != nil {
			t.Errorf("write websocket close: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	var sink captureSink
	err := streamCaptureLiveURLWithDialer(context.Background(), srv.URL, &sink, maxLogCaptureBytes, false, fixtureLiveLogDialer(srv))
	if err != nil {
		t.Fatalf("streamCaptureLiveURL: %v", err)
	}
	if got := sink.String(); got != "live line\n" {
		t.Fatalf("captured live logs = %q", got)
	}
}

func TestStreamCaptureLiveURLReturnsAbnormalCloseForUnboundedCapture(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, fixtureLiveLogFrame("live before close\n")); err != nil {
			t.Errorf("write websocket message: %v", err)
		}
		_ = conn.UnderlyingConn().Close()
	}))
	t.Cleanup(srv.Close)

	var sink captureSink
	err := streamCaptureLiveURLWithDialer(context.Background(), srv.URL, &sink, maxLogCaptureBytes, false, fixtureLiveLogDialer(srv))
	if err == nil {
		t.Fatal("expected abnormal close error for unbounded live capture")
	}
	if !strings.Contains(err.Error(), "close 1006") {
		t.Fatalf("error = %q, want close 1006", err)
	}
	if got := sink.String(); got != "live before close\n" {
		t.Fatalf("captured live logs = %q", got)
	}
}

func TestDOProviderCaptureLogsTreatsBoundedAbnormalCloseAfterDataAsSuccess(t *testing.T) {
	upgrader := websocket.Upgrader{}
	liveSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, fixtureLiveLogFrame("bounded live before close\n")); err != nil {
			t.Errorf("write websocket message: %v", err)
		}
		_ = conn.UnderlyingConn().Close()
	}))
	t.Cleanup(liveSrv.Close)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/apps":
			_, _ = w.Write([]byte(`{"apps":[{"id":"app-123","spec":{"name":"bmw-staging"}}]}`))
		case strings.HasPrefix(r.URL.Path, "/v2/apps/app-123/logs"):
			_, _ = w.Write([]byte(`{"live_url":"` + liveSrv.URL + `"}`))
		default:
			t.Fatalf("unexpected API path: %s", r.URL.String())
		}
	}))
	t.Cleanup(apiSrv.Close)

	p := NewDOProvider()
	if err := p.Initialize(context.Background(), map[string]any{"token": "test-token"}); err != nil {
		t.Fatal(err)
	}
	p.client.BaseURL = mustURL(t, apiSrv.URL+"/v2/")
	p.liveLogDialer = fixtureLiveLogDialer(liveSrv)

	var sink captureSink
	err := p.CaptureLogs(context.Background(), interfaces.LogCaptureRequest{
		ResourceName:    "bmw-staging",
		ResourceType:    "infra.container_service",
		LogType:         "RUN",
		Follow:          true,
		DurationSeconds: 1,
	}, &sink)
	if err != nil {
		t.Fatalf("CaptureLogs: %v", err)
	}
	if got := sink.String(); got != "bounded live before close\n" {
		t.Fatalf("captured live logs = %q", got)
	}
}

func TestDOProviderCaptureLogsNormalizesHTTPSLiveURL(t *testing.T) {
	upgrader := websocket.Upgrader{}
	liveSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, fixtureLiveLogFrame("live via https url\n")); err != nil {
			t.Errorf("write websocket message: %v", err)
		}
		if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); err != nil {
			t.Errorf("write websocket close: %v", err)
		}
	}))
	t.Cleanup(liveSrv.Close)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/apps":
			_, _ = w.Write([]byte(`{"apps":[{"id":"app-123","spec":{"name":"bmw-staging"}}]}`))
		case strings.HasPrefix(r.URL.Path, "/v2/apps/app-123/logs"):
			_, _ = w.Write([]byte(`{"live_url":"` + liveSrv.URL + `"}`))
		default:
			t.Fatalf("unexpected API path: %s", r.URL.String())
		}
	}))
	t.Cleanup(apiSrv.Close)

	p := NewDOProvider()
	if err := p.Initialize(context.Background(), map[string]any{"token": "test-token"}); err != nil {
		t.Fatal(err)
	}
	p.client.BaseURL = mustURL(t, apiSrv.URL+"/v2/")
	p.liveLogDialer = fixtureLiveLogDialer(liveSrv)

	var sink captureSink
	err := p.CaptureLogs(context.Background(), interfaces.LogCaptureRequest{
		ResourceName: "bmw-staging",
		ResourceType: "infra.container_service",
		LogType:      "RUN",
		Follow:       true,
	}, &sink)
	if err != nil {
		t.Fatalf("CaptureLogs: %v", err)
	}
	if got := sink.String(); got != "live via https url\n" {
		t.Fatalf("captured live logs = %q", got)
	}
}

func TestStreamCaptureLiveURLRejectsOversizedMessage(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, fixtureLiveLogFrame(string(bytes.Repeat([]byte("x"), 64))))
	}))
	t.Cleanup(srv.Close)

	var sink captureSink
	err := streamCaptureLiveURLWithDialer(context.Background(), srv.URL, &sink, 8, false, fixtureLiveLogDialer(srv))
	if err == nil {
		t.Fatal("expected oversized live log frame error")
	}
	if !strings.Contains(err.Error(), "read live logs") {
		t.Fatalf("error = %q, want read live logs context", err)
	}
	if sink.Len() != 0 {
		t.Fatalf("captured oversized live logs: %q", sink.String())
	}
}

type cancelOnFirstLiveChunk struct {
	captureSink
	cancel context.CancelFunc
}

func (s *cancelOnFirstLiveChunk) WriteLogChunk(chunk interfaces.LogChunk) error {
	err := s.captureSink.WriteLogChunk(chunk)
	s.cancel()
	return err
}

func TestStreamCaptureLiveURLExitsOnContextCancel(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"data":"ready"}`)); err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sink := &cancelOnFirstLiveChunk{cancel: cancel}

	err := streamCaptureLiveURLWithDialer(ctx, srv.URL, sink, maxLogCaptureBytes, false, fixtureLiveLogDialer(srv))
	if err != nil || ctx.Err() != context.Canceled || sink.String() != "ready" {
		t.Fatal("ready live connection did not terminate cleanly on caller cancellation")
	}
}

type fakeLogCaptureStream struct {
	pb.IaCProviderLogCapture_CaptureLogsServer
	buf bytes.Buffer
}

func (s *fakeLogCaptureStream) Context() context.Context {
	return context.Background()
}

func (s *fakeLogCaptureStream) Send(chunk *pb.LogChunk) error {
	_, err := s.buf.Write(chunk.GetData())
	return err
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func wsURL(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

func fixtureHistoricGzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestHistoricCaptureDecodesArchivedAndHTTPGzip(t *testing.T) {
	raw := []byte("time=2027-01-01T09:57:41Z level=INFO msg=fixture\n")
	zipped := fixtureHistoricGzip(t, raw)
	double := fixtureHistoricGzip(t, zipped)
	for _, tc := range []struct {
		name, media, encoding string
		body                  []byte
		wantErr               bool
	}{
		{"plain", "text/plain", "", raw, false},
		{"standalone archive", "application/gzip", "", zipped, false},
		{"archive magic", "application/octet-stream", "", zipped, false},
		{"HTTP encoding", "text/plain", "gzip", zipped, false},
		{"HTTP archived type single encoding", "application/gzip", "gzip", zipped, false},
		{"HTTP-wrapped archive", "application/gzip", "gzip", double, false},
		{"truncated archive", "application/gzip", "", zipped[:len(zipped)-5], true},
		{"invalid advertised archive", "application/gzip", "", raw, true},
		{"invalid transport encoding", "text/plain", "br", raw, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept-Encoding") != "identity" {
					t.Error("transport decoding not explicitly bounded")
				}
				w.Header().Set("Content-Type", tc.media)
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			got, wire, err := fetchCaptureLogBounded(t.Context(), srv.URL, 4096, 4096)
			if tc.wantErr {
				if err == nil || len(got) != 0 {
					t.Fatal("malformed archive admitted")
				}
				return
			}
			if err != nil || !bytes.Equal(got, raw) || wire != len(tc.body) {
				t.Fatalf("archive text or wire accounting mismatch: %v", err)
			}
		})
	}
}

func TestHistoricCaptureBoundedRawAndDecoded(t *testing.T) {
	raw := bytes.Repeat([]byte("x"), 256)
	zipped := fixtureHistoricGzip(t, raw)
	for _, tc := range []struct {
		name, encoding string
		body           []byte
		wire, decoded  int
	}{
		{"raw input", "", raw, 128, 512},
		{"gzip wire", "", zipped, len(zipped) - 1, 512},
		{"gzip decoded", "", zipped, 512, 128},
		{"HTTP decoded", "gzip", zipped, 512, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			got, _, err := fetchCaptureLogBounded(t.Context(), srv.URL, tc.wire, tc.decoded)
			if !errors.Is(err, errHistoricLogsLimit) || len(got) != 0 {
				t.Fatalf("oversized input admitted: %v", err)
			}
		})
	}
}

func TestDOProviderHistoricCaptureCompleteArchiveSet(t *testing.T) {
	for _, variant := range []string{"complete", "partial", "empty", "unavailable", "overlimit", "too-many"} {
		t.Run(variant, func(t *testing.T) {
			calls := map[string]int{}
			var callsMu sync.Mutex
			compressed := fixtureHistoricGzip(t, []byte("same\nsecond"))
			large := bytes.Repeat([]byte("x"), 6<<20)
			logs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callsMu.Lock()
				calls[r.URL.Path]++
				callsMu.Unlock()
				switch r.URL.Path {
				case "/first":
					_, _ = w.Write([]byte("first\nsame\n"))
				case "/second":
					w.Header().Set("Content-Type", "application/gzip")
					_, _ = w.Write(compressed)
				case "/third":
					_, _ = w.Write([]byte("same\n"))
				case "/empty":
				case "/bad":
					http.Error(w, "sensitive response body", http.StatusBadGateway)
				case "/large1", "/large2":
					_, _ = w.Write(large)
				default:
					t.Error("unexpected fixture log URL")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer logs.Close()
			urls := []string{logs.URL + "/first", logs.URL + "/second?signature=secret", logs.URL + "/first", logs.URL + "/third"}
			want := error(nil)
			switch variant {
			case "partial":
				urls = []string{logs.URL + "/first", logs.URL + "/bad?signature=secret"}
				want = errHistoricLogsPartial
			case "empty":
				urls = []string{logs.URL + "/empty"}
				want = errHistoricLogsEmpty
			case "unavailable":
				urls = nil
				want = errHistoricLogsUnavailable
			case "overlimit":
				urls = []string{logs.URL + "/large1", logs.URL + "/large2"}
				want = errHistoricLogsLimit
			case "too-many":
				urls = make([]string, maxHistoricLogURLs+1)
				for n := range urls {
					urls[n] = logs.URL + "/first"
				}
				want = errHistoricLogsLimit
			}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/apps/exact-app/deployments/exact-deployment/logs" {
					t.Errorf("unexpected owning GetLogs route: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.URL.Query().Get("type") != "RUN" || r.URL.Query().Get("tail_lines") != "20" || r.URL.Query().Get("component_name") != "api" {
					t.Error("wrong scoped log request")
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"historic_urls": urls}); err != nil {
					t.Error(err)
				}
			}))
			defer api.Close()
			p := NewDOProvider()
			if err := p.Initialize(t.Context(), map[string]any{"token": "synthetic-token"}); err != nil {
				t.Fatal(err)
			}
			p.client.BaseURL = mustURL(t, api.URL+"/v2/")
			var sink captureSink
			err := p.CaptureLogs(t.Context(), interfaces.LogCaptureRequest{ResourceName: "fixture", ResourceType: "infra.container_service", ProviderID: "exact-app", DeploymentID: "exact-deployment", ComponentName: "api", LogType: "RUN", TailLines: 20}, &sink)
			callsMu.Lock()
			defer callsMu.Unlock()
			if want != nil {
				if !errors.Is(err, want) || sink.Len() != 0 {
					t.Fatalf("incomplete/no archive emitted or wrong category: %v", err)
				}
				if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), logs.URL) || strings.Contains(err.Error(), "sensitive response body") {
					t.Fatal("log transport leaked URL or body")
				}
				if variant == "too-many" && len(calls) != 0 {
					t.Fatal("over-count archives fetched")
				}
				return
			}
			if err != nil || sink.String() != "first\nsame\nsame\nsecond\nsame\n" || calls["/first"] != 1 || calls["/second"] != 1 || calls["/third"] != 1 {
				t.Fatalf("archive order, exact URL dedup, repeated lines, or boundary wrong: %v", err)
			}
		})
	}
}

func TestHistoricCaptureRefusesAmbiguousContentHeaders(t *testing.T) {
	zipped := fixtureHistoricGzip(t, []byte("log fixture\n"))
	for _, tc := range []struct {
		name            string
		encoding, media []string
	}{
		{"repeated encoding", []string{"gzip", "identity"}, []string{"text/plain"}},
		{"repeated equal encoding", []string{"gzip", "gzip"}, []string{"text/plain"}},
		{"multiple coding in one field", []string{"gzip, identity"}, []string{"text/plain"}},
		{"empty encoding", []string{""}, []string{"text/plain"}},
		{"repeated media", nil, []string{"application/gzip", "text/plain"}},
		{"repeated equal media", nil, []string{"application/gzip", "application/gzip"}},
		{"multiple media in one field", nil, []string{"application/gzip, text/plain"}},
		{"invalid media", nil, []string{"application/gzip; missing-equals"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, v := range tc.encoding {
					w.Header().Add("Content-Encoding", v)
				}
				for _, v := range tc.media {
					w.Header().Add("Content-Type", v)
				}
				_, _ = w.Write(zipped)
			}))
			defer srv.Close()
			got, _, err := fetchCaptureLogBounded(t.Context(), srv.URL, 4096, 4096)
			if err == nil || len(got) != 0 {
				t.Fatal("ambiguous media/coding response admitted")
			}
		})
	}
	// A comma in an actual quoted parameter is not a second media type.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", `application/gzip; name="fixture,log.gz"`)
		_, _ = w.Write(zipped)
	}))
	defer srv.Close()
	if got, _, err := fetchCaptureLogBounded(t.Context(), srv.URL, 4096, 4096); err != nil || string(got) != "log fixture\n" {
		t.Fatalf("valid single media type refused: %v", err)
	}
}

func TestHistoricCaptureRedirectProtectsSignedURL(t *testing.T) {
	var reached, referer atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		if r.Header.Get("Referer") != "" {
			referer.Store(true)
		}
		_, _ = w.Write([]byte("redirected log\n"))
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	if got, _, err := fetchCaptureLogBounded(t.Context(), source.URL+"?signature=fixture-secret", 4096, 4096); err != nil || string(got) != "redirected log\n" || !reached.Load() || referer.Load() {
		t.Fatalf("redirect did not preserve bytes or leaked signed referrer: %v", err)
	}
	reached.Store(false)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer secure.Close()
	// Actual trusted TLS loopback connection using the same production
	// redirect callback. No insecure TLS configuration or global transport.
	client := secure.Client()
	client.CheckRedirect = historicCaptureRedirect
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, secure.URL+"?signature=fixture-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(req)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, errHistoricLogFetch) || reached.Load() {
		t.Fatal("HTTPS signed archive followed insecure downgrade")
	}
}

func fixtureLiveLogDialer(server *httptest.Server) *websocket.Dialer {
	d := newLiveLogDialer()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	d.TLSClientConfig.RootCAs = roots
	return d
}

func fixtureLiveLogFrame(s string) []byte {
	raw, _ := json.Marshal(map[string]string{"data": s})
	return raw
}
