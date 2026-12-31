package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	sdk "github.com/GoCodeAlone/workflow/plugin/external/sdk"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestDOIaCServer_DropletPricingCancellation(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			var block atomic.Bool
			var calls atomic.Int32
			started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/v2/sizes" {
					t.Error("unexpected pricing request")
				}
				if block.Load() {
					close(started)
					select {
					case <-r.Context().Done():
						close(canceled)
					case <-release:
					}
					return
				}
				_, _ = fmt.Fprint(w, `{"sizes":[{"slug":"s-2vcpu-4gb","available":true,"regions":["nyc3"],"price_monthly":24}]}`)
			}))
			t.Cleanup(func() { close(release); srv.Close() })
			p := NewDOProvider()
			if err := p.Initialize(contextWithPricingHTTPClient(t, srv), map[string]any{"token": "fake", "region": "nyc3"}); err != nil {
				t.Fatal(err)
			}
			listener := bufconn.Listen(iacServerTestBufSize)
			t.Cleanup(func() { _ = listener.Close() })
			server := grpc.NewServer()
			if err := sdk.RegisterAllIaCProviderServices(server, newDOIaCServer(p)); err != nil {
				t.Fatal(err)
			}
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			conn, err := grpc.NewClient("passthrough:///pricing",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
				grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			client := pb.NewIaCProviderValidatorClient(conn)
			plan := &interfaces.IaCPlan{Actions: []interfaces.PlanAction{{Action: "create", Resource: interfaces.ResourceSpec{Name: "host", Type: "infra.droplet", Config: map[string]any{"size": "s-2vcpu-4gb", "region": "nyc3", "max_monthly_usd": 24}}}}}
			wirePlan, err := planToPB(plan)
			if err != nil {
				t.Fatal(err)
			}
			warmupCtx, warmupCancel := context.WithTimeout(t.Context(), iacServerTestRPCDeadline)
			defer warmupCancel()
			response, err := client.ValidatePlan(warmupCtx, &pb.ValidatePlanRequest{Plan: wirePlan})
			if err != nil || len(response.GetDiagnostics()) != 1 || response.Diagnostics[0].Severity != pb.PlanDiagnosticSeverity_PLAN_DIAGNOSTIC_INFO {
				t.Fatalf("typed quote RPC failed: %v", err)
			}
			var quote drivers.DropletPriceQuote
			if err := json.Unmarshal([]byte(response.Diagnostics[0].Message), &quote); err != nil || quote.MonthlyUSD != 24 || quote.CheckedAt.IsZero() {
				t.Fatal("RPC did not expose a typed live quote diagnostic")
			}
			delete(plan.Actions[0].Resource.Config, "max_monthly_usd")
			uncapped, err := planToPB(plan)
			if err != nil {
				t.Fatal(err)
			}
			if response, err := client.ValidatePlan(warmupCtx, &pb.ValidatePlanRequest{Plan: uncapped}); err != nil || len(response.GetDiagnostics()) != 0 || calls.Load() != 1 {
				t.Fatal("uncapped RPC performed pricing lookup")
			}
			block.Store(true)
			ctx, cancel := context.WithCancel(t.Context())
			wantCode := codes.Canceled
			if mode == "deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				wantCode = codes.DeadlineExceeded
			}
			defer cancel()
			returned := make(chan error, 1)
			go func() { _, err := client.ValidatePlan(ctx, &pb.ValidatePlanRequest{Plan: wirePlan}); returned <- err }()
			select {
			case <-started:
			case <-time.After(iacServerTestRPCDeadline):
				t.Fatal("cancellation fixture never reached pricing API")
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case err := <-returned:
				if status.Code(err) != wantCode {
					t.Fatalf("RPC cancellation code = %v, want %v", status.Code(err), wantCode)
				}
			case <-time.After(iacServerTestRPCDeadline):
				t.Fatal("RPC did not terminate")
			}
			select {
			case <-canceled:
			case <-time.After(2 * time.Second):
				t.Fatal("gRPC cancellation did not reach pricing HTTP request")
			}
		})
	}
}

// Exercise the server method directly as well as the mounted gRPC test above.
// A client can independently observe its own deadline, masking a server that
// incorrectly returns a diagnostic response with OK status on cancellation.
func TestDOIaCServer_DropletPricingCancellationAtServerBoundary(t *testing.T) {
	var calls atomic.Int32
	started, interrupted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v2/sizes" {
			t.Error("unexpected pricing request")
		}
		close(started)
		select {
		case <-r.Context().Done():
			close(interrupted)
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	p := NewDOProvider()
	if err := p.Initialize(contextWithPricingHTTPClient(t, srv), map[string]any{"token": "fake", "region": "nyc3"}); err != nil {
		t.Fatal(err)
	}
	server := newDOIaCServer(p)
	plan := &interfaces.IaCPlan{Actions: []interfaces.PlanAction{{Action: "create", Resource: interfaces.ResourceSpec{Name: "host", Type: "infra.droplet", Config: map[string]any{"size": "s-2vcpu-4gb", "region": "nyc3", "max_monthly_usd": 24}}}}}
	wirePlan, err := planToPB(plan)
	if err != nil {
		t.Fatal(err)
	}
	req := &pb.ValidatePlanRequest{Plan: wirePlan}
	t.Run("already_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		response, err := server.ValidatePlan(ctx, req)
		if response != nil || status.Code(err) != codes.Canceled || calls.Load() != 0 {
			t.Fatalf("canceled RPC returned response=%v code=%v HTTP calls=%d", response != nil, status.Code(err), calls.Load())
		}
	})
	t.Run("already_expired", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		response, err := server.ValidatePlan(ctx, req)
		if response != nil || status.Code(err) != codes.DeadlineExceeded || calls.Load() != 0 {
			t.Fatalf("expired RPC returned response=%v code=%v HTTP calls=%d", response != nil, status.Code(err), calls.Load())
		}
	})
	t.Run("canceled_during_provider_lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type result struct {
			response *pb.ValidatePlanResponse
			err      error
		}
		returned := make(chan result, 1)
		go func() {
			response, err := server.ValidatePlan(ctx, req)
			returned <- result{response, err}
		}()
		select {
		case <-started:
		case <-time.After(iacServerTestRPCDeadline):
			t.Fatal("fixture never reached pricing provider")
		}
		cancel()
		select {
		case got := <-returned:
			if got.response != nil || status.Code(got.err) != codes.Canceled {
				t.Fatalf("interrupted RPC returned response=%v code=%v", got.response != nil, status.Code(got.err))
			}
		case <-time.After(iacServerTestRPCDeadline):
			t.Fatal("direct server did not terminate")
		}
		select {
		case <-interrupted:
		case <-time.After(iacServerTestRPCDeadline):
			t.Fatal("server cancellation did not reach pricing HTTP request")
		}
		if calls.Load() != 1 {
			t.Fatalf("pricing requests=%d, want 1", calls.Load())
		}
	})
}

func TestDOIaCServer_DropletHourlyCapCanonicalWire(t *testing.T) {
	var over atomic.Bool
	var quotes, creates atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sizes":
			quotes.Add(1)
			hourly := "0.14286"
			if over.Load() {
				hourly = "0.14287"
			}
			_, _ = fmt.Fprintf(w, `{"sizes":[{"slug":"s-8vcpu-16gb","available":true,"regions":["nyc3"],"price_monthly":96,"price_hourly":%s}]}`, hourly)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/droplets":
			creates.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				body["name"] != "host" || body["size"] != "s-8vcpu-16gb" || body["region"] != "nyc3" {
				t.Error("unexpected synthetic create request")
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `{"droplet":{"id":100,"name":"host","status":"active","size":{"slug":"s-8vcpu-16gb"},"region":{"slug":"nyc3"},"networks":{"v4":[{"ip_address":"10.0.0.2","type":"private"}]}}}`)
		default:
			t.Error("unexpected synthetic provider request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	p := NewDOProvider()
	if err := p.Initialize(contextWithPricingHTTPClient(t, srv), map[string]any{"token": "fake", "region": "nyc3"}); err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(iacServerTestBufSize)
	t.Cleanup(func() { _ = listener.Close() })
	server := grpc.NewServer()
	if err := sdk.RegisterAllIaCProviderServices(server, newDOIaCServer(p)); err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///hourly-pricing",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	required := pb.NewIaCProviderRequiredClient(conn)
	driver := pb.NewResourceDriverClient(conn)
	validator := pb.NewIaCProviderValidatorClient(conn)
	// wfctl's existing typed ResourceSpec serializes provider-specific
	// configuration as JSON bytes, including optional numeric fields.
	spec := &pb.ResourceSpec{Name: "host", Type: "infra.droplet",
		ConfigJson: []byte(`{"size":"s-8vcpu-16gb","region":"nyc3","max_hourly_usd":0.14286,"max_monthly_usd":96}`)}
	ctx, cancel := context.WithTimeout(t.Context(), iacServerTestRPCDeadline)
	defer cancel()
	planned, err := required.Plan(ctx, &pb.PlanRequest{Desired: []*pb.ResourceSpec{spec}})
	if err != nil || len(planned.GetPlan().GetActions()) != 1 || creates.Load() != 0 || quotes.Load() == 0 {
		t.Fatalf("matched typed plan refused or mutated: %v", err)
	}
	action := planned.GetPlan().GetActions()[0]
	var config map[string]any
	if err := json.Unmarshal(action.GetResource().GetConfigJson(), &config); err != nil ||
		config["max_hourly_usd"] != 0.14286 || config["max_monthly_usd"] != float64(96) {
		t.Fatal("typed plan lost hourly or monthly cap")
	}
	validated, err := validator.ValidatePlan(ctx, &pb.ValidatePlanRequest{Plan: planned.GetPlan()})
	if err != nil || len(validated.GetDiagnostics()) != 1 ||
		validated.GetDiagnostics()[0].Severity != pb.PlanDiagnosticSeverity_PLAN_DIAGNOSTIC_INFO {
		t.Fatalf("matched typed validation refused: %v", err)
	}
	var quote drivers.DropletPriceQuote
	if err := json.Unmarshal([]byte(validated.GetDiagnostics()[0].Message), &quote); err != nil ||
		quote.HourlyUSD != 0.14286 || quote.MaxHourlyUSD != 0.14286 ||
		quote.MonthlyUSD != 96 || quote.MaxMonthlyUSD != 96 {
		t.Fatal("live typed quote omitted exact cap")
	}
	before := quotes.Load()
	created, err := driver.Create(ctx, &pb.ResourceCreateRequest{ResourceType: "infra.droplet", Spec: action.GetResource()})
	if err != nil || created.GetOutput().GetProviderId() != "100" || creates.Load() != 1 || quotes.Load() <= before {
		t.Fatalf("matched typed create did not freshly quote and reach only fixture: %v", err)
	}
	over.Store(true)
	before = quotes.Load()
	if _, err := required.Plan(ctx, &pb.PlanRequest{Desired: []*pb.ResourceSpec{spec}}); err == nil || quotes.Load() <= before || creates.Load() != 1 {
		t.Fatal("over-cap fresh typed plan did not refuse")
	}
	before = quotes.Load()
	validated, err = validator.ValidatePlan(ctx, &pb.ValidatePlanRequest{Plan: planned.GetPlan()})
	if err != nil || len(validated.GetDiagnostics()) != 1 ||
		validated.GetDiagnostics()[0].Severity != pb.PlanDiagnosticSeverity_PLAN_DIAGNOSTIC_ERROR ||
		quotes.Load() <= before || creates.Load() != 1 {
		t.Fatal("over-cap stale typed plan validation did not refuse")
	}
	before = quotes.Load()
	if _, err := driver.Create(ctx, &pb.ResourceCreateRequest{ResourceType: "infra.droplet", Spec: action.GetResource()}); err == nil ||
		quotes.Load() <= before || creates.Load() != 1 {
		t.Fatal("over-cap stale typed plan reached provider mutation")
	}
}
