package internal

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *doIaCServer) CaptureLogs(req *pb.CaptureLogsRequest, stream pb.IaCProviderLogCapture_CaptureLogsServer) error {
	return captureRPCError(s.provider.CaptureLogs(stream.Context(), logCaptureRequestFromPB(req), streamLogSink{stream: stream}))
}

// The streaming RPC must preserve only closed owning-provider categories.
// Raw SDK/transport text never crosses this boundary. Existing wfctl
// capture reports expose the standard gRPC code without parsing messages.
func captureRPCError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "digitalocean CaptureLogs: canceled")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "digitalocean CaptureLogs: deadline exceeded")
	case errors.Is(err, errCaptureProviderUninitialized):
		return status.Error(codes.FailedPrecondition, errCaptureProviderUninitialized.Error())
	case errors.Is(err, errCaptureResourceRequired):
		return status.Error(codes.InvalidArgument, errCaptureResourceRequired.Error())
	case errors.Is(err, errCaptureUnsupportedResource):
		return status.Error(codes.InvalidArgument, errCaptureUnsupportedResource.Error())
	case errors.Is(err, errCaptureUnsupportedLogType):
		return status.Error(codes.InvalidArgument, errCaptureUnsupportedLogType.Error())
	case errors.Is(err, errCaptureAppNotFound):
		return status.Error(codes.NotFound, errCaptureAppNotFound.Error())
	case errors.Is(err, errHistoricLogsLiveOnly):
		return status.Error(codes.FailedPrecondition, errHistoricLogsLiveOnly.Error())
	case errors.Is(err, errHistoricLogsUnavailable):
		return status.Error(codes.NotFound, errHistoricLogsUnavailable.Error())
	case errors.Is(err, errHistoricLogsEmpty):
		return status.Error(codes.FailedPrecondition, errHistoricLogsEmpty.Error())
	case errors.Is(err, errHistoricLogsPartial):
		return status.Error(codes.DataLoss, errHistoricLogsPartial.Error())
	case errors.Is(err, errHistoricLogsLimit):
		return status.Error(codes.ResourceExhausted, errHistoricLogsLimit.Error())
	case errors.Is(err, errLiveLogsUnavailable):
		return status.Error(codes.NotFound, errLiveLogsUnavailable.Error())
	case errors.Is(err, errLiveLogsEmpty):
		return status.Error(codes.FailedPrecondition, errLiveLogsEmpty.Error())
	case errors.Is(err, errLiveLogLimit):
		return status.Error(codes.ResourceExhausted, errLiveLogLimit.Error())
	case errors.Is(err, errLiveLogFrame):
		return status.Error(codes.DataLoss, errLiveLogFrame.Error())
	case errors.Is(err, errLiveLogURL):
		return status.Error(codes.FailedPrecondition, errLiveLogURL.Error())
	case errors.Is(err, errLiveLogConnect):
		return status.Error(codes.Unavailable, errLiveLogConnect.Error())
	case errors.Is(err, errLiveLogRead):
		return status.Error(codes.DataLoss, errLiveLogRead.Error())
	case errors.Is(err, errCaptureMetadataInvalid):
		return status.Error(codes.Internal, errCaptureMetadataInvalid.Error())
	}
	var metadata *captureMetadataError
	if errors.As(err, &metadata) && metadata != nil {
		switch metadata.status {
		case http.StatusBadRequest:
			return status.Error(codes.InvalidArgument, "digitalocean CaptureLogs: metadata request refused")
		case http.StatusUnauthorized:
			return status.Error(codes.Unauthenticated, "digitalocean CaptureLogs: metadata authentication refused")
		case http.StatusForbidden:
			return status.Error(codes.PermissionDenied, "digitalocean CaptureLogs: metadata permission refused")
		case http.StatusNotFound:
			return status.Error(codes.NotFound, "digitalocean CaptureLogs: metadata target not found")
		case http.StatusTooManyRequests:
			return status.Error(codes.ResourceExhausted, "digitalocean CaptureLogs: metadata rate limit")
		case 0, http.StatusRequestTimeout:
			return status.Error(codes.Unavailable, "digitalocean CaptureLogs: metadata request unconfirmed")
		default:
			if metadata.status >= 500 && metadata.status <= 599 {
				return status.Error(codes.Unavailable, "digitalocean CaptureLogs: metadata service unavailable")
			}
			return status.Error(codes.Internal, "digitalocean CaptureLogs: metadata request failed")
		}
	}
	// Stream Send may return a standard gRPC cancellation status rather
	// than the Go context sentinel. Preserve just these two closed codes.
	switch status.Code(err) {
	case codes.Canceled:
		return status.Error(codes.Canceled, "digitalocean CaptureLogs: canceled")
	case codes.DeadlineExceeded:
		return status.Error(codes.DeadlineExceeded, "digitalocean CaptureLogs: deadline exceeded")
	}
	// A stream write/connect/read error can contain a signed proxy URL or
	// authority detail. Never echo it, even if a lower layer used gRPC.
	return status.Error(codes.Internal, "digitalocean CaptureLogs: capture failed")
}

func logCaptureRequestFromPB(req *pb.CaptureLogsRequest) interfaces.LogCaptureRequest {
	if req == nil {
		return interfaces.LogCaptureRequest{}
	}
	return interfaces.LogCaptureRequest{
		ResourceName:    req.GetResourceName(),
		ResourceType:    req.GetResourceType(),
		ProviderID:      req.GetProviderId(),
		ComponentName:   req.GetComponentName(),
		LogType:         logCaptureTypeFromPB(req.GetLogType()),
		TailLines:       int(req.GetTailLines()),
		Follow:          req.GetFollow(),
		DurationSeconds: req.GetDurationSeconds(),
		DeploymentID:    req.GetDeploymentId(),
	}
}

func logCaptureTypeFromPB(t pb.LogCaptureType) string {
	switch t {
	case pb.LogCaptureType_LOG_CAPTURE_TYPE_BUILD:
		return "BUILD"
	case pb.LogCaptureType_LOG_CAPTURE_TYPE_DEPLOY:
		return "DEPLOY"
	case pb.LogCaptureType_LOG_CAPTURE_TYPE_RUN_RESTARTED:
		return "RUN_RESTARTED"
	case pb.LogCaptureType_LOG_CAPTURE_TYPE_UNSPECIFIED, pb.LogCaptureType_LOG_CAPTURE_TYPE_RUN:
		return "RUN"
	default:
		return "invalid"
	}
}

type streamLogSink struct {
	stream pb.IaCProviderLogCapture_CaptureLogsServer
}

func (s streamLogSink) WriteLogChunk(chunk interfaces.LogChunk) error {
	if s.stream == nil {
		return fmt.Errorf("digitalocean CaptureLogs: nil stream")
	}
	return s.stream.Send(&pb.LogChunk{
		Data:   append([]byte(nil), chunk.Data...),
		Source: chunk.Source,
		Eof:    chunk.EOF,
	})
}

var _ interfaces.LogCaptureSink = (*discardLogSink)(nil)

type discardLogSink struct{}

func (*discardLogSink) WriteLogChunk(interfaces.LogChunk) error { return nil }
