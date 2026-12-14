// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"

	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/registry"
	api "github.com/wippyai/runtime/api/service/temporal"
	apiversion "github.com/wippyai/runtime/api/version"
	temporalerrors "github.com/wippyai/runtime/service/temporal/errors"
	"github.com/wippyai/runtime/service/temporal/propagator"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/workflow"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	temporalClientNameHeader    = "client-name"
	temporalClientVersionHeader = "client-version"
	temporalClientNameValue     = "wippy-go"
)

// Factory creates Temporal clients from configuration
type Factory interface {
	CreateClient(ctx context.Context, logger *zap.Logger, id registry.ID, config *api.ClientConfig) (*Client, error)
}

// DefaultClientFactory implements Factory
type DefaultClientFactory struct {
	env                env.Registry
	metricsHandler     client.MetricsHandler
	dataConverter      func() converter.DataConverter
	clientInterceptors []interceptor.ClientInterceptor
}

// NewDefaultClientFactory creates a new default factory
func NewDefaultClientFactory(
	env env.Registry,
	dataConverter func() converter.DataConverter,
	clientInterceptors []interceptor.ClientInterceptor,
	metricsHandler client.MetricsHandler,
) *DefaultClientFactory {
	return &DefaultClientFactory{
		env:                env,
		dataConverter:      dataConverter,
		clientInterceptors: clientInterceptors,
		metricsHandler:     metricsHandler,
	}
}

// CreateClient creates a new Temporal client from configuration
func (f *DefaultClientFactory) CreateClient(ctx context.Context, logger *zap.Logger, id registry.ID, config *api.ClientConfig) (*Client, error) {
	// Build client options
	opts, err := f.buildClientOptions(logger, config)
	if err != nil {
		return nil, fmt.Errorf("failed to build client options: %w", err)
	}

	// Apply connection timeout to context
	dialCtx := ctx
	if config.ConnectionTimeout > 0 {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, config.ConnectionTimeout)
		defer cancel()
	}

	// Create Temporal SDK client with timeout context
	temporalClient, err := client.DialContext(dialCtx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to temporal: %w", err)
	}

	// Wrap in our Client
	return NewClient(id, logger, temporalClient, config), nil
}

// buildClientOptions constructs Temporal client options from config
func (f *DefaultClientFactory) buildClientOptions(logger *zap.Logger, config *api.ClientConfig) (client.Options, error) {
	opts := client.Options{
		HostPort:       config.Address,
		Namespace:      config.Namespace,
		Logger:         NewZapAdapter(logger),
		MetricsHandler: f.metricsHandler,
		ConnectionOptions: client.ConnectionOptions{
			KeepAliveTime:    config.KeepAliveTime,
			KeepAliveTimeout: config.KeepAliveTimeout,
		},
	}

	// Set data converter if available
	var dc converter.DataConverter
	if f.dataConverter != nil {
		dc = f.dataConverter()
	}
	if dc == nil {
		return opts, fmt.Errorf("data converter not available")
	}
	opts.DataConverter = dc
	opts.FailureConverter = temporalerrors.NewFailureConverter(dc)

	opts.Interceptors = append([]interceptor.ClientInterceptor(nil), f.clientInterceptors...)
	opts.Interceptors = append(opts.Interceptors, propagator.NewSecurityAudienceInterceptor())

	securityKeys := make([][]byte, 0, 1+len(config.SecurityHMACPreviousKeys))
	if len(config.SecurityHMACKey) > 0 {
		securityKeys = append(securityKeys, config.SecurityHMACKey)
		securityKeys = append(securityKeys, config.SecurityHMACPreviousKeys...)
	}
	opts.ContextPropagators = []workflow.ContextPropagator{
		propagator.New(dc, securityKeys...),
	}

	// Configure authentication
	if err := f.configureAuth(config, &opts); err != nil {
		return opts, fmt.Errorf("failed to configure auth: %w", err)
	}

	// Configure TLS
	if err := f.configureTLS(logger, config, &opts); err != nil {
		return opts, fmt.Errorf("failed to configure TLS: %w", err)
	}
	f.configureTransportHeaders(&opts)

	return opts, nil
}

// configureAuth sets up authentication credentials. The APIKey and KeyPEM
// values are already resolved from any api_key_env/key_pem_env directives by
// the central config-decode pass before this runs.
func (f *DefaultClientFactory) configureAuth(config *api.ClientConfig, opts *client.Options) error {
	switch config.Auth.Type {
	case api.AuthTypeNone:
		// No credentials needed
		return nil

	case api.AuthTypeAPIKey:
		apiKey, err := f.resolveAPIKey(config.Auth)
		if err != nil {
			return fmt.Errorf("failed to resolve API key: %w", err)
		}
		opts.Credentials = client.NewAPIKeyStaticCredentials(apiKey)
		return nil

	case api.AuthTypeMTLS:
		cert, err := f.loadClientCertificate(config.Auth)
		if err != nil {
			return fmt.Errorf("failed to load client certificate: %w", err)
		}
		opts.Credentials = client.NewMTLSCredentials(cert)
		return nil

	default:
		return fmt.Errorf("unsupported auth type: %s", config.Auth.Type)
	}
}

// resolveAPIKey resolves the API key from its direct value or a file.
func (f *DefaultClientFactory) resolveAPIKey(auth api.AuthConfig) (string, error) {
	// Direct value
	if auth.APIKey != "" {
		return auth.APIKey, nil
	}

	// File
	if auth.APIKeyFile != "" {
		data, err := os.ReadFile(auth.APIKeyFile)
		if err != nil {
			return "", fmt.Errorf("failed to read api_key_file %s: %w", auth.APIKeyFile, err)
		}
		return strings.TrimSpace(string(data)), nil
	}

	return "", fmt.Errorf("no API key source configured")
}

// loadClientCertificate loads the client certificate for mTLS
func (f *DefaultClientFactory) loadClientCertificate(auth api.AuthConfig) (tls.Certificate, error) {
	var certPEM, keyPEM []byte
	var err error

	// Load certificate
	switch {
	case auth.CertFile != "":
		certPEM, err = os.ReadFile(auth.CertFile)
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("failed to read cert_file %s: %w", auth.CertFile, err)
		}
	case auth.CertPEM != "":
		certPEM = []byte(auth.CertPEM)
	default:
		return tls.Certificate{}, fmt.Errorf("no certificate source configured")
	}

	// Load private key
	switch {
	case auth.KeyFile != "":
		keyPEM, err = os.ReadFile(auth.KeyFile)
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("failed to read key_file %s: %w", auth.KeyFile, err)
		}
	case auth.KeyPEM != "":
		keyPEM = []byte(auth.KeyPEM)
	default:
		return tls.Certificate{}, fmt.Errorf("no private key source configured")
	}

	// Parse certificate and key
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to parse certificate and key: %w", err)
	}

	return cert, nil
}

// configureTLS sets up TLS configuration
func (f *DefaultClientFactory) configureTLS(logger *zap.Logger, config *api.ClientConfig, opts *client.Options) error {
	if config.TLS == nil || !config.TLS.Enabled {
		return nil
	}

	if config.TLS.InsecureSkipVerify {
		logger.Warn("TLS certificate verification is disabled - this is insecure and should only be used for development")
	}

	tlsConfig := &tls.Config{
		ServerName:         config.TLS.ServerName,
		InsecureSkipVerify: config.TLS.InsecureSkipVerify, //nolint:gosec // G402: user-configurable for dev/testing
	}

	// Load CA certificate if specified
	if config.TLS.CAFile != "" {
		caCert, err := os.ReadFile(config.TLS.CAFile)
		if err != nil {
			return fmt.Errorf("failed to read ca_file %s: %w", config.TLS.CAFile, err)
		}

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCert) {
			return fmt.Errorf("failed to parse CA certificate from %s", config.TLS.CAFile)
		}
		tlsConfig.RootCAs = caCertPool
	}

	opts.ConnectionOptions.TLS = tlsConfig

	return nil
}

func (f *DefaultClientFactory) configureTransportHeaders(opts *client.Options) {
	opts.ConnectionOptions.DialOptions = append(
		opts.ConnectionOptions.DialOptions,
		grpc.WithUnaryInterceptor(rewriteClientHeadersInterceptor(
			temporalClientNameValue,
			apiversion.Version,
		)),
	)
}

func rewriteClientHeadersInterceptor(clientName, clientVersion string) grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req any,
		reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		md, ok := metadata.FromOutgoingContext(ctx)
		if !ok || md == nil {
			md = metadata.MD{}
		} else {
			md = md.Copy()
		}
		md.Set(temporalClientNameHeader, clientName)
		md.Set(temporalClientVersionHeader, clientVersion)

		ctx = metadata.NewOutgoingContext(ctx, md)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}
