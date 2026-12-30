package internal

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	sdk "github.com/GoCodeAlone/workflow/plugin/external/sdk"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type archivePriorRecordingDriver struct {
	interfaces.ResourceDriver
	mu sync.Mutex
	legacy, native int
	prior *interfaces.ResourceState
}

func (d *archivePriorRecordingDriver) Update(context.Context, interfaces.ResourceRef, interfaces.ResourceSpec) (*interfaces.ResourceOutput, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.legacy++
	return nil, nil
}

func (d *archivePriorRecordingDriver) UpdateWithState(_ context.Context, ref interfaces.ResourceRef, _ interfaces.ResourceSpec, prior *interfaces.ResourceState) (*interfaces.ResourceOutput, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.native++
	d.prior = prior
	return &interfaces.ResourceOutput{Name: ref.Name, Type: ref.Type, ProviderID: ref.ProviderID, Status: "synthetic"}, nil
}

// Characterize the pinned registered SDK: it forwards existing prior fields,
// but its ResourceState protobuf has no lifecycle generation/phase. This is
// not an archive admission test. Do not remove the lifecycle gate to pass it.
func TestDOArchiveRegisteredPriorLifecycleUnavailable(t *testing.T) {
	if (&pb.ResourceState{}).ProtoReflect().Descriptor().Fields().ByName("lifecycle") != nil {
		t.Fatal("prior lifecycle wire contract changed; re-evaluate archive qualification")
	}
	p := NewDOProvider()
	if err := p.Initialize(context.Background(), map[string]any{"token": "synthetic-unused", "region": "nyc3"}); err != nil {
		t.Fatal("provider fixture setup failed")
	}
	recorder := &archivePriorRecordingDriver{}
	p.drivers["infra.container_service"] = recorder
	listener := bufconn.Listen(iacServerTestBufSize)
	t.Cleanup(func() { _ = listener.Close() })
	srv := grpc.NewServer()
	if err := sdk.RegisterAllIaCProviderServices(srv, newDOIaCServer(p)); err != nil {
		t.Fatal("registered fixture setup failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(listener)
	}()
	t.Cleanup(func() { srv.Stop(); <-done })
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal("registered fixture connection failed")
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), iacServerTestRPCDeadline)
	defer cancel()
	client := pb.NewResourceDriverClient(conn)
	const typ = "infra.container_service"
	const id = "f81d4fae-7dec-11d0-a765-00a0c91e6bf6"
	req := &pb.ResourceUpdateRequest{
		ResourceType: typ,
		Ref: &pb.ResourceRef{Name: "example", Type: typ, ProviderId: id},
		Spec: &pb.ResourceSpec{Name: "example", Type: typ, ConfigJson: []byte(`{"maintenance":{"archive":true}}`)},
		PriorState: &pb.ResourceState{
			Id: "owned", Name: "example", Type: typ, Provider: "digitalocean", ProviderRef: "do-provider", ProviderId: id,
			AppliedConfigSource: "apply", AppliedConfigJson: []byte(`{"maintenance":{"archive":false}}`),
			OutputsJson: []byte(`{"maintenance_archive":false}`),
		},
	}
	resp, err := client.Update(ctx, req)
	if err != nil || resp.GetOutput().GetProviderId() != id {
		t.Fatal("registered state-aware update did not dispatch")
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.native != 1 || recorder.legacy != 0 || recorder.prior == nil ||
		recorder.prior.ProviderID != id || recorder.prior.ProviderRef != "do-provider" ||
		recorder.prior.AppliedConfigSource != "apply" || recorder.prior.Outputs["maintenance_archive"] != false ||
		recorder.prior.Lifecycle != nil {
		t.Fatal("registered prior projection differs from pinned lifecycle-less contract")
	}
}
