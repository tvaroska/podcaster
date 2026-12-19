package job

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fakeCloudRunClient struct {
	mu     sync.Mutex
	reqs   []*runpb.RunJobRequest
	ctxs   []context.Context
	err    error
	closed bool
	run    func(ctx context.Context, req *runpb.RunJobRequest) error
}

func (f *fakeCloudRunClient) RunJob(ctx context.Context, req *runpb.RunJobRequest) error {
	if f.run != nil {
		return f.run(ctx, req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	f.ctxs = append(f.ctxs, ctx)
	return f.err
}

func (f *fakeCloudRunClient) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeCloudRunClient) last() *runpb.RunJobRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		return nil
	}
	return f.reqs[len(f.reqs)-1]
}

func TestCloudRunJobName(t *testing.T) {
	got, err := cloudRunJobName("demo-proj", "europe-west1", "podcaster-worker")
	if err != nil {
		t.Fatal(err)
	}
	want := "projects/demo-proj/locations/europe-west1/jobs/podcaster-worker"
	if got != want {
		t.Fatalf("name %q, want %q", got, want)
	}
}

func TestCloudRunJobNameRejectsInvalid(t *testing.T) {
	cases := []struct {
		name, project, region, job string
	}{
		{"empty project", "", "us-central1", "podcaster-worker"},
		{"empty region", "demo", "", "podcaster-worker"},
		{"empty job", "demo", "us-central1", ""},
		{"whitespace", "  ", "us-central1", "podcaster-worker"},
		{"full resource path as job", "demo", "us-central1", "projects/demo/locations/us-central1/jobs/podcaster-worker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cloudRunJobName(tc.project, tc.region, tc.job)
			if !errors.Is(err, ErrInvalidJobIdentity) {
				t.Fatalf("got %v, want ErrInvalidJobIdentity", err)
			}
		})
	}
}

func TestNewCloudRunValidatesIdentityBeforeDial(t *testing.T) {
	// Must fail before constructing a GAPIC client (no credentials needed).
	_, err := NewCloudRun(t.Context(), "", "us-central1", "podcaster-worker")
	if !errors.Is(err, ErrInvalidJobIdentity) {
		t.Fatalf("got %v, want ErrInvalidJobIdentity", err)
	}
}

func TestCloudRunEnqueueSetsEpisodeOverride(t *testing.T) {
	fake := &fakeCloudRunClient{}
	d := newCloudRunDispatcher("projects/p/locations/r/jobs/j", fake)

	if err := d.Enqueue(t.Context(), "ep_01ja2b3c4d5e6f"); err != nil {
		t.Fatal(err)
	}
	req := fake.last()
	if req == nil {
		t.Fatal("RunJob was not called")
	}
	if req.Name != "projects/p/locations/r/jobs/j" {
		t.Fatalf("job name %q", req.Name)
	}
	if req.ValidateOnly {
		t.Fatal("expected a real run, not validate-only")
	}
	overrides := req.GetOverrides().GetContainerOverrides()
	if len(overrides) != 1 {
		t.Fatalf("container overrides: %d", len(overrides))
	}
	env := overrides[0].GetEnv()
	if len(env) != 1 {
		t.Fatalf("env vars: %d", len(env))
	}
	if env[0].GetName() != "EPISODE_ID" {
		t.Fatalf("env name %q", env[0].GetName())
	}
	if env[0].GetValue() != "ep_01ja2b3c4d5e6f" {
		t.Fatalf("env value %q", env[0].GetValue())
	}
	if env[0].GetValueSource() != nil {
		t.Fatal("EPISODE_ID must be a literal, not a secret source")
	}
}

func TestCloudRunEnqueueTrimsEpisodeID(t *testing.T) {
	fake := &fakeCloudRunClient{}
	d := newCloudRunDispatcher("projects/p/locations/r/jobs/j", fake)
	if err := d.Enqueue(t.Context(), "  ep_trim  "); err != nil {
		t.Fatal(err)
	}
	if got := fake.last().GetOverrides().GetContainerOverrides()[0].GetEnv()[0].GetValue(); got != "ep_trim" {
		t.Fatalf("trimmed value %q", got)
	}
}

func TestCloudRunEnqueueRejectsEmptyID(t *testing.T) {
	fake := &fakeCloudRunClient{}
	d := newCloudRunDispatcher("projects/p/locations/r/jobs/j", fake)
	for _, id := range []string{"", "   "} {
		err := d.Enqueue(t.Context(), id)
		if !errors.Is(err, ErrEpisodeIDRequired) {
			t.Fatalf("id %q: got %v, want ErrEpisodeIDRequired", id, err)
		}
	}
	if fake.last() != nil {
		t.Fatal("API must not be called for an empty episode id")
	}
}

func TestCloudRunEnqueueWrapsAPIError(t *testing.T) {
	want := errors.New("quota exceeded")
	fake := &fakeCloudRunClient{err: want}
	d := newCloudRunDispatcher("projects/p/locations/r/jobs/j", fake)

	err := d.Enqueue(t.Context(), "ep_1")
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want wrapped quota error", err)
	}
	if !strings.Contains(err.Error(), "run cloud run job") {
		t.Fatalf("error should name the operation: %v", err)
	}
}

func TestCloudRunEnqueuePropagatesContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	fake := &fakeCloudRunClient{
		run: func(ctx context.Context, req *runpb.RunJobRequest) error {
			return ctx.Err()
		},
	}
	d := newCloudRunDispatcher("projects/p/locations/r/jobs/j", fake)
	err := d.Enqueue(ctx, "ep_1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestCloudRunClose(t *testing.T) {
	fake := &fakeCloudRunClient{}
	d := newCloudRunDispatcher("projects/p/locations/r/jobs/j", fake)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if !fake.closed {
		t.Fatal("expected client Close")
	}
	var nild *CloudRunDispatcher
	if err := nild.Close(); err != nil {
		t.Fatalf("nil dispatcher Close: %v", err)
	}
}

type fakeRunJobsGRPCServer struct {
	runpb.UnimplementedJobsServer
	longrunningpb.UnimplementedOperationsServer
	mu      sync.Mutex
	reqs    []*runpb.RunJobRequest
	opPolls atomic.Int32
}

func (s *fakeRunJobsGRPCServer) RunJob(_ context.Context, req *runpb.RunJobRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	s.mu.Unlock()
	return &longrunningpb.Operation{
		Name: "projects/p/locations/r/operations/exec-pending",
		Done: false,
	}, nil
}

func (s *fakeRunJobsGRPCServer) GetOperation(context.Context, *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	s.opPolls.Add(1)
	return nil, errors.New("unexpected GetOperation poll")
}

func (s *fakeRunJobsGRPCServer) WaitOperation(context.Context, *longrunningpb.WaitOperationRequest) (*longrunningpb.Operation, error) {
	s.opPolls.Add(1)
	return nil, errors.New("unexpected WaitOperation poll")
}

func TestCloudRunEnqueueIsFireAndForget(t *testing.T) {
	// Exercise the real gcpJobsClient GAPIC adapter against an in-process gRPC server
	// returning an unfinished LRO (Done=false): Enqueue must return nil immediately
	// without polling GetOperation/WaitOperation.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	fakeSrv := &fakeRunJobsGRPCServer{}
	runpb.RegisterJobsServer(srv, fakeSrv)
	longrunningpb.RegisterOperationsServer(srv, fakeSrv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	gapicClient, err := run.NewJobsClient(t.Context(), option.WithGRPCConn(conn))
	if err != nil {
		t.Fatalf("run.NewJobsClient: %v", err)
	}
	d := newCloudRunDispatcher("projects/p/locations/r/jobs/j", &gcpJobsClient{client: gapicClient})
	t.Cleanup(func() { _ = d.Close() })

	if err := d.Enqueue(t.Context(), "ep_fire_and_forget"); err != nil {
		t.Fatalf("Enqueue returned error on unfinished LRO: %v", err)
	}
	if polls := fakeSrv.opPolls.Load(); polls != 0 {
		t.Fatalf("Enqueue polled LRO %d times; must be fire-and-forget", polls)
	}
	fakeSrv.mu.Lock()
	defer fakeSrv.mu.Unlock()
	if len(fakeSrv.reqs) != 1 {
		t.Fatalf("expected 1 RunJob RPC, got %d", len(fakeSrv.reqs))
	}
	gotName := fakeSrv.reqs[0].GetName()
	gotEnv := fakeSrv.reqs[0].GetOverrides().GetContainerOverrides()[0].GetEnv()[0]
	if gotName != "projects/p/locations/r/jobs/j" || gotEnv.GetName() != "EPISODE_ID" || gotEnv.GetValue() != "ep_fire_and_forget" {
		t.Fatalf("unexpected RunJobRequest: name=%q env=%+v", gotName, gotEnv)
	}
}
