package internal

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"github.com/digitalocean/godo"
	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestMountedDOLogCaptureClosedStatus(t *testing.T) {
	const canary = "fixture-signed-url-canary"
	const apiPath = "/v2/apps/exact-app/deployments/exact-deployment/logs"
	for _, tc := range []struct {
		name                           string
		httpStatus                     int
		metadata                       string
		follow                         bool
		logtype                        pb.LogCaptureType
		code                           codes.Code
		message, text, source          string
		wantAPI, wantArchive, wantLive int32
	}{
		{name: "uninitialized", code: codes.FailedPrecondition, message: "provider not initialized"},
		{name: "http-400", httpStatus: 400, code: codes.InvalidArgument, message: "metadata request refused", wantAPI: 1},
		{name: "http-401", httpStatus: 401, code: codes.Unauthenticated, message: "metadata authentication refused", wantAPI: 1},
		{name: "http-403", httpStatus: 403, code: codes.PermissionDenied, message: "metadata permission refused", wantAPI: 1},
		{name: "http-404", httpStatus: 404, code: codes.NotFound, message: "metadata target not found", wantAPI: 1},
		{name: "http-429", httpStatus: 429, code: codes.ResourceExhausted, message: "metadata rate limit", wantAPI: 1},
		{name: "http-500", httpStatus: 500, code: codes.Unavailable, message: "metadata service unavailable", wantAPI: 1},
		{name: "malformed-metadata", metadata: "malformed", code: codes.Internal, message: "log metadata incomplete", wantAPI: 1},
		{name: "no-url", metadata: "none", code: codes.NotFound, message: "historic logs unavailable", wantAPI: 1},
		{name: "live-only-no-follow", metadata: "live", code: codes.FailedPrecondition, message: "historic logs unavailable; live URL advertised", wantAPI: 1},
		{name: "live-only-restarted-no-follow", metadata: "live", logtype: pb.LogCaptureType_LOG_CAPTURE_TYPE_RUN_RESTARTED, code: codes.FailedPrecondition, message: "historic logs unavailable; live URL advertised", wantAPI: 1},
		{name: "historic-empty", metadata: "empty", code: codes.FailedPrecondition, message: "historic logs empty", wantAPI: 1, wantArchive: 1},
		{name: "historic-incomplete", metadata: "failed", code: codes.DataLoss, message: "historic log capture incomplete", wantAPI: 1, wantArchive: 1},
		{name: "historic-limit", metadata: "limit", code: codes.ResourceExhausted, message: "historic log limit exceeded", wantAPI: 1},
		{name: "historic-positive", metadata: "historic", code: codes.OK, text: "fixture archive\n", source: "historic", wantAPI: 1, wantArchive: 1},
		{name: "live-positive", metadata: "live", follow: true, code: codes.OK, text: "fixture live\n", source: "live", wantAPI: 1, wantLive: 1},
		{name: "live-restarted-positive", metadata: "live", follow: true, logtype: pb.LogCaptureType_LOG_CAPTURE_TYPE_RUN_RESTARTED, code: codes.OK, text: "fixture live\n", source: "live", wantAPI: 1, wantLive: 1},
		{name: "live-bounded-duration-positive", metadata: "live-hold", follow: true, code: codes.OK, text: "fixture live\n", source: "live", wantAPI: 1, wantLive: 1},
		{name: "live-mounted-parent-cancel", metadata: "live-cancel", follow: true, code: codes.Canceled, text: "fixture live\n", source: "live", wantAPI: 1, wantLive: 1},
		{name: "live-empty", metadata: "live-empty", follow: true, code: codes.FailedPrecondition, message: "no live log bytes observed", wantAPI: 1, wantLive: 1},
		{name: "live-empty-frame", metadata: "live-empty-frame", follow: true, code: codes.FailedPrecondition, message: "no live log bytes observed", wantAPI: 1, wantLive: 1},
		{name: "live-malformed", metadata: "live-malformed", follow: true, code: codes.DataLoss, message: "live log frame incomplete", wantAPI: 1, wantLive: 1},
		{name: "live-duplicate", metadata: "live-duplicate", follow: true, code: codes.DataLoss, message: "live log frame incomplete", wantAPI: 1, wantLive: 1},
		{name: "live-trailing", metadata: "live-trailing", follow: true, code: codes.DataLoss, message: "live log frame incomplete", wantAPI: 1, wantLive: 1},
		{name: "live-alias", metadata: "live-alias", follow: true, code: codes.DataLoss, message: "live log frame incomplete", wantAPI: 1, wantLive: 1},
		{name: "live-plaintext", metadata: "live-plaintext", follow: true, code: codes.DataLoss, message: "live log frame incomplete", wantAPI: 1, wantLive: 1},
		{name: "live-untrusted", metadata: "live-untrusted", follow: true, code: codes.Unavailable, message: "connect live logs failed", wantAPI: 1},
		{name: "live-insecure", metadata: "live-insecure", follow: true, code: codes.FailedPrecondition, message: "invalid live log URL", wantAPI: 1},
		{name: "live-bad-query", metadata: "live-bad-query", follow: true, code: codes.FailedPrecondition, message: "invalid live log URL", wantAPI: 1},
		{name: "follow-no-live-url", metadata: "none", follow: true, code: codes.NotFound, message: "live logs unavailable", wantAPI: 1},
		{name: "unknown-log-type", logtype: pb.LogCaptureType(99), code: codes.InvalidArgument, message: "unsupported log_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var apiCalls, archiveCalls, liveCalls atomic.Int32
			archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				archiveCalls.Add(1)
				if r.Header.Get("Authorization") != "" {
					t.Error("provider token reached archive")
				}
				if tc.metadata == "failed" {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, canary)
					return
				}
				if tc.metadata != "empty" {
					_, _ = io.WriteString(w, "fixture archive\n")
				}
			}))
			defer archive.Close()
			liveClosed := make(chan bool, 1)
			upgrader := websocket.Upgrader{}
			live := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				liveCalls.Add(1)
				if r.Header.Get("Authorization") != "" || r.URL.Query().Get("token") != canary {
					t.Error("wrong live proxy auth custody")
				}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if tc.metadata != "live-empty" {
					frame := `{"data":"fixture live\n","ignored":"fixture-signed-url-canary"}`
					switch tc.metadata {
					case "live-empty-frame":
						frame = `{"data":""}`
					case "live-malformed":
						frame = `{"data":null}`
					case "live-duplicate":
						frame = `{"data":"fixture","data":"fixture-signed-url-canary"}`
					case "live-trailing":
						frame = `{"data":"fixture"}{}`
					case "live-alias":
						frame = `{"data":"fixture","Data":"fixture-signed-url-canary"}`
					case "live-plaintext":
						frame = "fixture-signed-url-canary"
					}
					if conn.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
						return
					}
				}
				if tc.metadata == "live-hold" || tc.metadata == "live-cancel" {
					_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
					_, _, readErr := conn.ReadMessage()
					if tc.metadata == "live-cancel" {
						var timeout net.Error
						timedOut := errors.As(readErr, &timeout) && timeout.Timeout()
						liveClosed <- readErr != nil && !timedOut
					}
					return
				}
				_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			}))
			defer live.Close()
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				apiCalls.Add(1)
				logtype := "RUN"
				if tc.logtype == pb.LogCaptureType_LOG_CAPTURE_TYPE_RUN_RESTARTED {
					logtype = "RUN_RESTARTED"
				}
				wantFollow := "false"
				if tc.follow {
					wantFollow = "true"
				}
				if r.Method != http.MethodGet || r.URL.Path != apiPath || r.URL.Query().Get("component_name") != "api" || r.URL.Query().Get("type") != logtype || r.URL.Query().Get("tail_lines") != "20" || r.Header.Get("Authorization") != "Bearer fixture-token" || r.URL.Query().Get("follow") != wantFollow {
					t.Error("wrong actual SDK deployment log request")
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.httpStatus != 0 {
					w.WriteHeader(tc.httpStatus)
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "fixture", "message": canary, "request_id": canary})
					return
				}
				reply := map[string]any{}
				switch tc.metadata {
				case "malformed":
					_, _ = io.WriteString(w, `{"historic_urls":[`)
					return
				case "historic", "empty", "failed":
					reply["historic_urls"] = []string{archive.URL + "/log?signature=" + canary}
				case "limit":
					urls := make([]string, 65)
					for i := range urls {
						urls[i] = archive.URL + "/log?signature=" + canary
					}
					reply["historic_urls"] = urls
				case "live", "live-hold", "live-cancel", "live-empty", "live-empty-frame", "live-malformed", "live-duplicate", "live-trailing", "live-alias", "live-plaintext", "live-untrusted":
					reply["live_url"] = live.URL + "/proxy?token=" + canary
				case "live-insecure":
					reply["live_url"] = strings.Replace(live.URL, "https://", "http://", 1) + "/proxy?token=" + canary
				case "live-bad-query":
					reply["live_url"] = live.URL + "/proxy?token=" + canary + "&token=other"
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer api.Close()
			p := NewDOProvider()
			if tc.name != "uninitialized" {
				client, err := godo.New(api.Client(), godo.SetBaseURL(api.URL+"/v2/"), godo.SetRequestHeaders(map[string]string{"Authorization": "Bearer fixture-token"}))
				if err != nil {
					t.Fatal(err)
				}
				p.client = client
				if tc.metadata != "live-untrusted" {
					p.liveLogDialer = newLiveLogDialer()
					roots := x509.NewCertPool()
					roots.AddCert(live.Certificate())
					p.liveLogDialer.TLSClientConfig.RootCAs = roots
				}
			}
			listener := bufconn.Listen(1 << 20)
			server := grpc.NewServer()
			pb.RegisterIaCProviderLogCaptureServer(server, newDOIaCServer(p))
			go func() { _ = server.Serve(listener) }()
			defer func() { server.Stop(); _ = listener.Close() }()
			cc, err := grpc.NewClient("passthrough:///owned-log-fixture", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
			if err != nil {
				t.Fatal(err)
			}
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			req := &pb.CaptureLogsRequest{
				ResourceName: "logical-app", ResourceType: "infra.container_service", ProviderId: "exact-app", DeploymentId: "exact-deployment", ComponentName: "api", LogType: tc.logtype, TailLines: 20, Follow: tc.follow, DurationSeconds: 1,
			}
			if tc.metadata == "live-cancel" {
				req.DurationSeconds = 7
			}
			stream, err := pb.NewIaCProviderLogCaptureClient(cc).CaptureLogs(ctx, req)
			var got bytes.Buffer
			if err == nil {
				for {
					chunk, recvErr := stream.Recv()
					if recvErr != nil {
						if recvErr == io.EOF {
							err = nil
						} else {
							err = recvErr
						}
						break
					}
					if chunk.GetSource() != tc.source {
						t.Error("unexpected emitted log source")
					}
					got.Write(chunk.GetData())
					if tc.metadata == "live-cancel" {
						cancel()
					}
				}
			}
			if status.Code(err) != tc.code || got.String() != tc.text {
				t.Errorf("mounted status=%v bytes=%d, want %v/%d", status.Code(err), got.Len(), tc.code, len(tc.text))
			}
			if tc.message != "" {
				st := status.Convert(err)
				if st.Message() != "digitalocean CaptureLogs: "+tc.message || strings.Contains(st.Message(), canary) || strings.Contains(st.Message(), "signature=") {
					t.Error("missing or unsafe closed RPC refusal")
				}
			}
			if tc.metadata == "live-cancel" {
				select {
				case closed := <-liveClosed:
					if !closed {
						t.Error("mounted cancel did not close live connection")
					}
				case <-time.After(6 * time.Second):
					t.Error("mounted cancel did not release live connection")
				}
			}
			if apiCalls.Load() != tc.wantAPI || archiveCalls.Load() != tc.wantArchive || liveCalls.Load() != tc.wantLive {
				t.Errorf("SDK/archive/live calls %d/%d/%d", apiCalls.Load(), archiveCalls.Load(), liveCalls.Load())
			}
		})
	}
}

func TestLiveCaptureAggregateLimitAcrossMessages(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"data":"aaaaaaaaaaaaaaaaaaaa"}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"data":"bbbbbbbbbbbbbbbbbbbb"}`))
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var sink captureSink
	dialer := newLiveLogDialer()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	dialer.TLSClientConfig.RootCAs = roots
	err := streamCaptureLiveURLWithDialer(ctx, server.URL, &sink, 50, false, dialer)
	if err == nil || sink.Len() != 20 {
		t.Error("aggregate live stream limit not enforced")
	}
}

type failingCaptureSendStream struct {
	pb.IaCProviderLogCapture_CaptureLogsServer
	err error
}

func (s failingCaptureSendStream) Send(*pb.LogChunk) error { return s.err }

func TestDOLogCaptureStreamSendCancellationStatus(t *testing.T) {
	const canary = "fixture-private-transport-text"
	for _, tc := range []struct {
		input, want codes.Code
		message     string
	}{
		{codes.Canceled, codes.Canceled, "canceled"},
		{codes.DeadlineExceeded, codes.DeadlineExceeded, "deadline exceeded"},
		{codes.PermissionDenied, codes.Internal, "capture failed"},
	} {
		t.Run(tc.input.String(), func(t *testing.T) {
			sink := streamLogSink{stream: failingCaptureSendStream{err: fmt.Errorf("send failed: %w", status.Error(tc.input, canary))}}
			err := captureRPCError(sink.WriteLogChunk(interfaces.LogChunk{Data: []byte("fixture")}))
			if status.Code(err) != tc.want || status.Convert(err).Message() != "digitalocean CaptureLogs: "+tc.message {
				t.Error("stream Send did not preserve only the closed cancellation classification")
			}
		})
	}
}
