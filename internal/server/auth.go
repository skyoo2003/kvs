package server

import (
	"context"
	"crypto/subtle"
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
