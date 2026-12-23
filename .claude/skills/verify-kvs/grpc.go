// Command grpc is the gRPC client verify.sh drives kvs with. kvs has no server reflection, so
// this uses the repo's own generated stubs.
// Usage: grpc <addr> get|put|delete|health [key] [value]
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	kvsv1 "github.com/skyoo2003/kvs/api/kvsv1"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: grpc <addr> get|put|delete|health [key] [value]")
	}
	op := args[1]
	args = append(args, "", "") // an omitted key is sent empty, so its refusal can be seen
	key, value := args[2], args[3]

	conn, err := grpc.NewClient(args[0], grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := kvsv1.NewKVStoreClient(conn)

	var reply any
	switch op {
	case "get":
		reply, err = client.Get(ctx, &kvsv1.GetRequest{Key: key})
	case "put":
		reply, err = client.Put(ctx, &kvsv1.PutRequest{Key: key, Value: value})
	case "delete":
		reply, err = client.Delete(ctx, &kvsv1.DeleteRequest{Key: key})
	case "health":
		reply, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	default:
		return fmt.Errorf("unknown operation %q", op)
	}
	if err != nil {
		return err
	}
	fmt.Printf("OK %v\n", reply)
	return nil
}
