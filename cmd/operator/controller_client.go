package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/operator/controller"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func newControllerManagementClient(endpoint, certFile, keyFile, caFile string) (pb.ManagementServiceClient, *grpc.ClientConn, error) {
	if endpoint == "" {
		return nil, nil, nil
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, nil, fmt.Errorf("--controller-cert-file, --controller-key-file and --controller-ca-file are required with --controller-endpoint")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load controller client certificate: %w", err)
	}
	caData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read controller CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caData) {
		return nil, nil, fmt.Errorf("failed to parse controller CA file")
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		MinVersion:   tls.VersionTLS12,
	}
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create controller client: %w", err)
	}
	return pb.NewManagementServiceClient(conn), conn, nil
}

func parseTargetType(value string) (store.TargetType, error) {
	return controller.ParseTargetType(value)
}
