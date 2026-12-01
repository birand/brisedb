package tlsconfig

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
)

// ServerFromEnv returns nil when TLS is disabled.
func ServerFromEnv() (*tls.Config, error) {
	cert, key := os.Getenv("BRISEDB_TLS_CERT_FILE"), os.Getenv("BRISEDB_TLS_KEY_FILE")
	if cert == "" && key == "" {
		return nil, nil
	}
	if cert == "" || key == "" {
		return nil, fmt.Errorf("BRISEDB_TLS_CERT_FILE and BRISEDB_TLS_KEY_FILE must be set together")
	}
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, fmt.Errorf("load TLS key pair: %w", err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}, nil
}

// Client builds a verifying TLS configuration for a primary connection.
// When caFile is empty, the system trust store is used.
func Client(enabled bool, caFile string) (*tls.Config, error) {
	if !enabled && caFile == "" {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read TLS CA: %w", err)
	}
	cfg.RootCAs = x509.NewCertPool()
	if !cfg.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("TLS CA file contains no certificates")
	}
	return cfg, nil
}
