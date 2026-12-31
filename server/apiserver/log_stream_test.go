package apiserver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	eventsourcepkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/eventsource"
	sensorpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/sensor"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wffake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/server/eventsource"
	"github.com/argoproj/argo-workflows/v4/server/sensor"
	servertypes "github.com/argoproj/argo-workflows/v4/server/types"
	"github.com/argoproj/argo-workflows/v4/server/workflow"
	grpcutil "github.com/argoproj/argo-workflows/v4/util/grpc"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// A container can write any bytes to its log, but protobuf refuses to marshal
// a string field that is not valid UTF-8, which ends the stream. These tests
// run the production log services behind a real gRPC server, because the
// failure is in the marshalling that calling a service directly skips.

// newLogServerConn serves the log services over gRPC, with one pod whose
// container log is podLog, and returns a connection to them.
func newLogServerConn(t *testing.T, podLog string) *grpc.ClientConn {
	t.Helper()
	kubeClient := kubefake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", Labels: map[string]string{
		common.LabelKeyWorkflow: "wf",
		"eventsource-name":      "es",
		"sensor-name":           "sensor",
	}}})
	kubeClient.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &runtime.Unknown{Raw: []byte(podLog)}, nil
	})
	wfClient := wffake.NewSimpleClientset(&wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "ns"}})

	// Server auth mode hands the fake clients to every request.
	gatekeeper, err := auth.NewGatekeeper(auth.Modes{auth.Server: true}, &servertypes.Clients{Workflow: wfClient, Kubernetes: kubeClient}, &rest.Config{}, nil, nil, nil, "", "", "", false, nil, time.Minute)
	require.NoError(t, err)
	grpcServer := grpc.NewServer(grpc.ChainStreamInterceptor(
		grpcutil.LoggerStreamServerInterceptor(logging.RequireLoggerFromContext(logging.TestContext(t.Context()))),
		gatekeeper.StreamServerInterceptor(),
	))
	workflowpkg.RegisterWorkflowServiceServer(grpcServer, workflow.NewServer(t.Context(), instanceid.NewService(""), nil, nil, wfClient, nil, nil, nil, nil, nil, nil, nil))
	eventsourcepkg.RegisterEventSourceServiceServer(grpcServer, eventsource.NewEventSourceServer())
	sensorpkg.RegisterSensorServiceServer(grpcServer, sensor.NewSensorServer())
	lis := bufconn.Listen(gatewayListenerBufferSize)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(gatewayEndpoint, gatewayDialOptions(lis, 1024*1024)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// receive reads n entries, failing the test if the stream ends or stalls first.
func receive[T any](t *testing.T, stream grpc.ServerStreamingClient[T], n int, text func(*T) string) []string {
	t.Helper()
	var got []string
	for range n {
		entry, err := stream.Recv()
		require.NoError(t, err, "stream ended after %d of %d entries", len(got), n)
		got = append(got, text(entry))
	}
	return got
}

func streamContext(t *testing.T) context.Context {
	t.Helper()
	// Event source and sensor streams never end by themselves.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestLogStream_InvalidUTF8(t *testing.T) {
	want := []string{"before", "caf\uFFFD!", "after"}
	// Event sources and sensors log JSON, whose fields replace those of the entry.
	const eventsLog = "before\n{\"msg\":\"caf\xe9!\"}\ncaf\xe9!\nafter\n"
	wantEvents := []string{"before", "caf\uFFFD!", "caf\uFFFD!", "after"}

	t.Run("workflow", func(t *testing.T) {
		client := workflowpkg.NewWorkflowServiceClient(newLogServerConn(t, "2026-01-01T00:00:01Z before\n2026-01-01T00:00:02Z caf\xe9!\n2026-01-01T00:00:03Z after\n"))
		stream, err := client.WorkflowLogs(streamContext(t), &workflowpkg.WorkflowLogRequest{Namespace: "ns", Name: "wf"})
		require.NoError(t, err)
		assert.Equal(t, want, receive(t, stream, len(want), (*workflowpkg.LogEntry).GetContent))
	})
	t.Run("event source", func(t *testing.T) {
		client := eventsourcepkg.NewEventSourceServiceClient(newLogServerConn(t, eventsLog))
		stream, err := client.EventSourcesLogs(streamContext(t), &eventsourcepkg.EventSourcesLogsRequest{Namespace: "ns"})
		require.NoError(t, err)
		assert.Equal(t, wantEvents, receive(t, stream, len(wantEvents), (*eventsourcepkg.LogEntry).GetMsg))
	})
	t.Run("sensor", func(t *testing.T) {
		client := sensorpkg.NewSensorServiceClient(newLogServerConn(t, eventsLog))
		stream, err := client.SensorsLogs(streamContext(t), &sensorpkg.SensorsLogsRequest{Namespace: "ns"})
		require.NoError(t, err)
		assert.Equal(t, wantEvents, receive(t, stream, len(wantEvents), (*sensorpkg.LogEntry).GetMsg))
	})
}
