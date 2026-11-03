package lxd

import (
	"context"
	"errors"
	"fmt"
	"os"

	lxdclient "github.com/canonical/lxd/client"
)

// Config holds the connection settings as file paths, so the PEM data comes from
// mounted secrets rather than environment variables or flags.
type Config struct {
	URL            string
	ClientCertFile string
	ClientKeyFile  string
	// ServerCertFile pins the LXD server certificate. LXD then verifies against the
	// certificate's own name, so the URL can be any address the server listens on.
	ServerCertFile string
	UserAgent      string
}

// Connect opens an HTTPS connection to LXD.
//
// ctx bounds every plain request the client makes, so pass the process context.
func Connect(ctx context.Context, cfg Config) (Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("LXD URL is not set")
	}

	clientCert, err := readPEM("client certificate", cfg.ClientCertFile)
	if err != nil {
		return nil, err
	}

	clientKey, err := readPEM("client key", cfg.ClientKeyFile)
	if err != nil {
		return nil, err
	}

	// Without a pinned server certificate LXD's self-signed one fails verification;
	// there is deliberately no insecure fallback.
	serverCert, err := readPEM("server certificate", cfg.ServerCertFile)
	if err != nil {
		return nil, err
	}

	server, err := lxdclient.ConnectLXDWithContext(ctx, cfg.URL, &lxdclient.ConnectionArgs{
		TLSClientCert: clientCert,
		TLSClientKey:  clientKey,
		TLSServerCert: serverCert,
		UserAgent:     cfg.UserAgent,
	})
	if err != nil {
		return nil, fmt.Errorf("connect to LXD at %s: %w", cfg.URL, err)
	}

	return NewClient(server), nil
}

func readPEM(what, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("LXD %s file is not set", what)
	}

	// The path is operator configuration, not request input.
	data, err := os.ReadFile(path) //nolint:gosec
	if err != nil {
		return "", fmt.Errorf("read LXD %s: %w", what, err)
	}

	return string(data), nil
}
