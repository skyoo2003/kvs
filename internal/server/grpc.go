package server

import (
	"context"
	"errors"
	"unicode/utf8"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpchealth "google.golang.org/grpc/health"
	grpchealthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/skyoo2003/kvs/api/kvsv1"
	"github.com/skyoo2003/kvs/internal/cluster"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

type kvStoreServer struct {
	kvsv1.UnimplementedKVStoreServer
	store *kvs.Store
}

// NewGRPCServer creates a server backed by store, or by a fresh store when store is nil. An
// empty password leaves the server open.
func NewGRPCServer(store *kvs.Store, password string) *grpc.Server {
	if store == nil {
		store = kvs.NewStore()
	}

	grpcServer := grpc.NewServer(requireGRPCPassword(password)...)
	kvsv1.RegisterKVStoreServer(grpcServer, &kvStoreServer{store: store})

	healthServer := grpchealth.NewServer()
	healthServer.SetServingStatus("", grpchealthv1.HealthCheckResponse_SERVING)
	healthServer.SetServingStatus(kvsv1.KVStore_ServiceDesc.ServiceName, grpchealthv1.HealthCheckResponse_SERVING)
	grpchealthv1.RegisterHealthServer(grpcServer, healthServer)

	return grpcServer
}

func (s *kvStoreServer) Get(_ context.Context, req *kvsv1.GetRequest) (*kvsv1.GetResponse, error) {
	if req.GetKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "key is required")
	}

	value, err := s.store.Get(req.GetKey())
	if err != nil {
		if errors.Is(err, kvs.ErrKeyNotFound) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		if errors.Is(err, kvs.ErrLoading) {
			return nil, status.Error(codes.Unavailable, err.Error())
		}

		return nil, status.Error(codes.Internal, "failed to read key")
	}

	stringValue, ok := value.(string)
	if !ok {
		return nil, status.Error(codes.Internal, "stored value is not a string")
	}

	if !utf8.ValidString(stringValue) {
		return nil, status.Error(codes.Internal, errNotUTF8)
	}

	return &kvsv1.GetResponse{Key: req.GetKey(), Value: stringValue}, nil
}

func (s *kvStoreServer) Put(_ context.Context, req *kvsv1.PutRequest) (*kvsv1.PutResponse, error) {
	if req.GetKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "key is required")
	}

	if err := s.store.Put(req.GetKey(), req.GetValue()); err != nil {
		if errors.Is(err, kvs.ErrNotLeader) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		if errors.Is(err, cluster.ErrWriteTooLarge) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		return nil, status.Error(codes.Internal, "failed to store key")
	}

	return &kvsv1.PutResponse{}, nil
}

func (s *kvStoreServer) Delete(_ context.Context, req *kvsv1.DeleteRequest) (*kvsv1.DeleteResponse, error) {
	if req.GetKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "key is required")
	}

	if err := s.store.Delete(req.GetKey()); err != nil {
		if errors.Is(err, kvs.ErrKeyNotFound) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		if errors.Is(err, kvs.ErrNotLeader) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}

		return nil, status.Error(codes.Internal, "failed to delete key")
	}

	return &kvsv1.DeleteResponse{}, nil
}
