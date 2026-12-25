package server

import (
	"context"
	"crypto/subtle"
	"log"
	"net"
	"net/http"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpchealthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// errUnauthenticated is what HTTP and gRPC say to a missing and to a wrong password alike.
const errUnauthenticated = "authentication required: send 'Authorization: Bearer' with the password"

// passwordMatches compares a client credential in constant time, so that a wrong guess does
// not leak how much of it was right.
func passwordMatches(candidate []byte, password string) bool {
	return subtle.ConstantTimeCompare(candidate, []byte(password)) == 1
}

func bearerMatches(authorization, password string) bool {
	scheme, token, _ := strings.Cut(authorization, " ")

	return strings.EqualFold(scheme, "Bearer") && passwordMatches([]byte(token), password)
}

// requireHTTPPassword guards everything next serves except the two probes, whose callers rarely can send
// a credential. An empty password leaves it open.
func requireHTTPPassword(next http.Handler, password string) http.Handler {
	if password == "" {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probe := r.URL.Path == healthzPath || r.URL.Path == readyzPath
		if !probe && !bearerMatches(r.Header.Get("Authorization"), password) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kvs"`)
			writeJSONError(w, http.StatusUnauthorized, errUnauthenticated)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// requireGRPCPassword guards every service on the server except the health check. An empty password leaves
// it open.
func requireGRPCPassword(password string) []grpc.ServerOption {
	if password == "" {
		return nil
	}

	check := func(ctx context.Context, method string) error {
		if strings.HasPrefix(method, "/"+grpchealthv1.Health_ServiceDesc.ServiceName+"/") {
			return nil
		}
		for _, authorization := range metadata.ValueFromIncomingContext(ctx, "authorization") {
			if bearerMatches(authorization, password) {
				return nil
			}
		}

		return status.Error(codes.Unauthenticated, errUnauthenticated)
	}

	return []grpc.ServerOption{
		grpc.UnaryInterceptor(func(
			ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
		) (any, error) {
			if err := check(ctx, info.FullMethod); err != nil {
				return nil, err
			}

			return handler(ctx, req)
		}),
		grpc.StreamInterceptor(func(
			srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler,
		) error {
			if err := check(stream.Context(), info.FullMethod); err != nil {
				return err
			}

			return handler(srv, stream)
		}),
	}
}

// warnUnprotected tells an operator who set a RESP password that it does not cover HTTP and gRPC, when
// another machine could reach either.
//
//nolint:gocritic // Settings read once at startup; a pointer would only invite mutation.
func warnUnprotected(cfg Config, listeners Listeners) {
	if cfg.RESPPassword == "" || cfg.HTTPGRPCPassword != "" {
		return
	}

	var open []string
	if !isLoopback(listeners.HTTP.Addr()) {
		open = append(open, "HTTP on "+listeners.HTTP.Addr().String())
	}
	if !isLoopback(listeners.GRPC.Addr()) {
		open = append(open, "gRPC on "+listeners.GRPC.Addr().String())
	}
	if len(open) == 0 {
		return
	}

	log.Printf("kvs: resp_password does not protect %s: anyone who can connect there can read and change "+
		"the same data; set http_grpc_password (KVS_HTTP_GRPC_PASSWORD), or listen on 127.0.0.1",
		strings.Join(open, " or "))
}

func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)

	return ok && tcp.IP.IsLoopback()
}
