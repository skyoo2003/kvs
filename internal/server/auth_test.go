package server

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpchealth "google.golang.org/grpc/health"
	grpchealthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/skyoo2003/kvs/api/kvsv1"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

const (
	testRESPPassword     = "for-redis"
	testHTTPGRPCPassword = "for-the-others"
)

// authServer is one running server with all three listeners, and the ways to ask each for a key.
type authServer struct {
	http, resp string
	grpc       *grpc.ClientConn
}

func startAuthServer(t *testing.T, respPassword, httpGRPCPassword string) authServer {
	t.Helper()

	var listeners Listeners
	var err error
	if listeners.HTTP, err = newTestListener(t); err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	if listeners.GRPC, err = newTestListener(t); err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	if listeners.RESP, err = newTestListener(t); err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	store := kvs.NewStore()
	if err = store.Put("k", "v"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- runListeners(ctx, store, listeners, respPassword, httpGRPCPassword, nil) }()
	conn, err := grpc.NewClient(listeners.GRPC.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		stop()
		if err := <-stopped; err != nil {
			t.Errorf("runListeners() error = %v", err)
		}
	})

	return authServer{http: listeners.HTTP.Addr().String(), grpc: conn, resp: listeners.RESP.Addr().String()}
}

func (s authServer) overHTTP(t *testing.T, path, password string) (code int, challenge string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+s.http+path, http.NoBody)
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	if password != "" {
		req.Header.Set("Authorization", "Bearer "+password)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s error = %v", path, err)
	}
	_ = res.Body.Close()

	return res.StatusCode, res.Header.Get("WWW-Authenticate")
}

func (s authServer) overGRPC(t *testing.T, password string) error {
	t.Helper()

	ctx := t.Context()
	if password != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+password)
	}
	_, err := kvsv1.NewKVStoreClient(s.grpc).Get(ctx, &kvsv1.GetRequest{Key: "k"})

	return err
}

func (s authServer) overRESP(t *testing.T, password string) error {
	t.Helper()

	client := redis.NewClient(&redis.Options{Addr: s.resp, Password: password})
	defer func() { _ = client.Close() }()

	return client.Get(t.Context(), "k").Err()
}

func TestPasswordsGuardTheirOwnListeners(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		respPassword, password string
		sent                   string
		respOpen, othersOpen   bool
	}{
		{name: "none set", respOpen: true, othersOpen: true},
		{name: "only RESP set", respPassword: testRESPPassword, othersOpen: true},
		{name: "only HTTP and gRPC set", password: testHTTPGRPCPassword, respOpen: true},
		{name: "none sent", respPassword: testRESPPassword, password: testHTTPGRPCPassword},
		{name: "wrong", respPassword: testRESPPassword, password: testHTTPGRPCPassword, sent: "wrong"},
		{
			name: "right for RESP", respPassword: testRESPPassword, password: testHTTPGRPCPassword,
			sent: testRESPPassword, respOpen: true,
		},
		{
			name: "right for HTTP and gRPC", respPassword: testRESPPassword, password: testHTTPGRPCPassword,
			sent: testHTTPGRPCPassword, othersOpen: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := startAuthServer(t, tt.respPassword, tt.password)

			wantStatus, wantChallenge, wantCode := http.StatusOK, "", codes.OK
			if !tt.othersOpen {
				wantStatus, wantChallenge, wantCode = http.StatusUnauthorized, `Bearer realm="kvs"`, codes.Unauthenticated
			}
			code, challenge := server.overHTTP(t, "/v1/keys/k", tt.sent)
			if code != wantStatus || challenge != wantChallenge {
				t.Errorf("HTTP = %d with challenge %q, want %d with %q", code, challenge, wantStatus, wantChallenge)
			}
			if err := server.overGRPC(t, tt.sent); status.Code(err) != wantCode {
				t.Errorf("gRPC error = %v, want %v", err, wantCode)
			}
			if err := server.overRESP(t, tt.sent); (err == nil) != tt.respOpen {
				t.Errorf("RESP error = %v, want open = %v", err, tt.respOpen)
			}

			for _, path := range []string{healthzPath, readyzPath} {
				if got, _ := server.overHTTP(t, path, ""); got != http.StatusOK {
					t.Errorf("GET %s = %d, want %d without a password", path, got, http.StatusOK)
				}
			}
			health := grpchealthv1.NewHealthClient(server.grpc)
			if _, err := health.Check(t.Context(), &grpchealthv1.HealthCheckRequest{}); err != nil {
				t.Errorf("health Check() error = %v, want none without a password", err)
			}
			watch, err := health.Watch(t.Context(), &grpchealthv1.HealthCheckRequest{})
			if err == nil {
				_, err = watch.Recv()
			}
			if err != nil {
				t.Errorf("health Watch() error = %v, want none without a password", err)
			}
		})
	}
}

func TestBearerMatches(t *testing.T) {
	for header, want := range map[string]bool{
		"Bearer s3cret": true, "bearer s3cret": true,
		"": false, "Bearer": false, "Bearer ": false, "s3cret": false, "Basic s3cret": false,
		"Bearer s3cre": false, "Bearer s3cret2": false, "Bearers3cret": false,
	} {
		if got := bearerMatches(header, "s3cret"); got != want {
			t.Errorf("bearerMatches(%q) = %v, want %v", header, got, want)
		}
	}
}

// Only the probes are named as open, so whatever is added to either server later starts out guarded.
func TestPasswordCoversWhatIsAddedLater(t *testing.T) {
	handler := requireHTTPPassword(NewHTTPHandler(nil), testHTTPGRPCPassword)
	for _, path := range []string{"/later", "/healthz/later", "/healthz/../v1/keys/k", "//v1/keys/k"} {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, newTestRequest(t, http.MethodGet, "http://kvs"+path, http.NoBody))
		if res.Code != http.StatusUnauthorized {
			t.Errorf("GET %s = %d, want %d", path, res.Code, http.StatusUnauthorized)
		}
	}

	listener, err := newTestListener(t)
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	server := NewGRPCServer(nil, testHTTPGRPCPassword)
	streams := grpchealthv1.Health_ServiceDesc.Streams
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "later.Service", HandlerType: (*grpchealthv1.HealthServer)(nil), Streams: streams,
	}, grpchealth.NewServer())
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer closeClientConn(t, conn)

	for sent, want := range map[string]codes.Code{
		"": codes.Unauthenticated, "wrong": codes.Unauthenticated, testHTTPGRPCPassword: codes.OK,
	} {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+sent)
		stream, err := conn.NewStream(ctx, &streams[0], "/later.Service/"+streams[0].StreamName)
		if err == nil {
			err = errors.Join(stream.SendMsg(&grpchealthv1.HealthCheckRequest{}), stream.CloseSend(),
				stream.RecvMsg(&grpchealthv1.HealthCheckResponse{}))
		}
		if status.Code(err) != want {
			t.Errorf("stream with password %q error = %v, want %v", sent, err, want)
		}
	}
}

func TestRunWarnsWhenOnlyRESPHasAPassword(t *testing.T) {
	const loopback, everywhere = "127.0.0.1:0", "0.0.0.0:0"

	for _, tt := range []struct {
		name                   string
		respPassword, password string
		httpAddr, grpcAddr     string
		want                   []string
	}{
		{"both reachable", testRESPPassword, "", everywhere, everywhere, []string{"HTTP on", "gRPC on"}},
		{"HTTP reachable", testRESPPassword, "", everywhere, loopback, []string{"HTTP on"}},
		{"gRPC reachable", testRESPPassword, "", loopback, everywhere, []string{"gRPC on"}},
		{"neither reachable", testRESPPassword, "", loopback, loopback, nil},
		{"both have a password", testRESPPassword, testHTTPGRPCPassword, everywhere, everywhere, nil},
		{"no password at all", "", "", everywhere, everywhere, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			// Run binds the listeners and warns before it looks at ctx, then stops at once.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			cfg := Config{
				HTTPAddr: tt.httpAddr, GRPCAddr: tt.grpcAddr,
				RESPPassword: tt.respPassword, HTTPGRPCPassword: tt.password,
			}
			if err := Run(ctx, cfg, kvs.NewStore()); err != nil {
				t.Fatalf("Run() error = %v", err)
			}

			lines := 0
			if len(tt.want) > 0 {
				lines = 1
			}
			if got := strings.Count(logged.String(), "resp_password"); got != lines {
				t.Fatalf("Run() warned %d times, want %d: %s", got, lines, &logged)
			}
			for _, name := range []string{"HTTP on", "gRPC on"} {
				want := strings.Contains(strings.Join(tt.want, ","), name)
				if got := strings.Contains(logged.String(), name); got != want {
					t.Errorf("warning names %q = %v, want %v: %s", name, got, want, &logged)
				}
			}
		})
	}
}
