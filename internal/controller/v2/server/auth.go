package server

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// peerCertificate extracts the verified client leaf certificate from gRPC mTLS.
func peerCertificate(ctx context.Context) (*x509.Certificate, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "client certificate is required")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.VerifiedChains) == 0 || len(tlsInfo.State.VerifiedChains[0]) == 0 {
		return nil, status.Error(codes.Unauthenticated, "verified client certificate is required")
	}
	return tlsInfo.State.VerifiedChains[0][0], nil
}

// peerIdentity extracts the authenticated client identity from the verified
// mTLS certificate. URI SANs are preferred, followed by DNS SANs and CN.
func peerIdentity(ctx context.Context) (string, error) {
	cert, err := peerCertificate(ctx)
	if err != nil {
		return "", err
	}
	identity := certificateIdentity(cert)
	if identity == "" {
		return "", status.Error(codes.Unauthenticated, "client certificate has no URI, DNS or common-name identity")
	}
	return identity, nil
}

func certificateFingerprint(cert *x509.Certificate) string {
	if cert == nil {
		return ""
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

func peerFingerprint(ctx context.Context) (string, error) {
	cert, err := peerCertificate(ctx)
	if err != nil {
		return "", err
	}
	return certificateFingerprint(cert), nil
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

func (s *Server) targetAllowed(identity, target string) bool {
	if !s.targetPolicyEnabled {
		return true
	}
	allowed, ok := s.targetPolicies[identity]
	if !ok {
		return false
	}
	if _, all := allowed["*"]; all {
		return true
	}
	_, ok = allowed[target]
	return ok
}

func (s *Server) authorizeTarget(identity, target string) error {
	if s.targetAllowed(identity, target) {
		return nil
	}
	return permissionDenied("identity %q is not authorized for deployment target %q", identity, target)
}

func (s *Server) requireGlobalTargetAccess(identity string) error {
	if !s.targetPolicyEnabled {
		return nil
	}
	if _, ok := s.targetPolicies[identity]["*"]; ok {
		return nil
	}
	return permissionDenied("identity %q is not authorized for global restore reconciliation", identity)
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
