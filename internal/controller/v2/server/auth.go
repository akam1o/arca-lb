package server

import (
	"context"
	"crypto/x509"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// peerIdentity extracts the authenticated client identity from the verified
// mTLS certificate. URI SANs are preferred, followed by DNS SANs and CN.
func peerIdentity(ctx context.Context) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "client certificate is required")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.VerifiedChains) == 0 || len(tlsInfo.State.VerifiedChains[0]) == 0 {
		return "", status.Error(codes.Unauthenticated, "verified client certificate is required")
	}
	identity := certificateIdentity(tlsInfo.State.VerifiedChains[0][0])
	if identity == "" {
		return "", status.Error(codes.Unauthenticated, "client certificate has no URI, DNS or common-name identity")
	}
	return identity, nil
}

func certificateIdentity(cert *x509.Certificate) string {
	if cert == nil {
		return ""
	}
	if len(cert.URIs) > 0 && cert.URIs[0] != nil {
		return cert.URIs[0].String()
	}
	if len(cert.DNSNames) > 0 {
		return cert.DNSNames[0]
	}
	if cert.Subject.CommonName != "" {
		return cert.Subject.CommonName
	}
	return ""
}

func (s *Server) requireManagement(ctx context.Context) (string, error) {
	identity, err := peerIdentity(ctx)
	if err != nil {
		return "", err
	}
	if _, ok := s.managementIdentities[identity]; !ok {
		return "", status.Errorf(codes.PermissionDenied, "identity %q is not allowed to call ManagementService", identity)
	}
	return identity, nil
}

func requirePeer(ctx context.Context) (string, error) {
	return peerIdentity(ctx)
}

func invalidArgument(format string, args ...any) error {
	return status.Errorf(codes.InvalidArgument, format, args...)
}

func permissionDenied(format string, args ...any) error {
	return status.Errorf(codes.PermissionDenied, format, args...)
}

func unavailable(err error) error {
	return status.Errorf(codes.Unavailable, "%v", err)
}
