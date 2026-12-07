// Command omni-infra-provider-lxd is a Sidero Omni infrastructure provider that
// creates Talos VMs on LXD.
package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/canonical/lxd/shared/units"
	"github.com/siderolabs/omni/client/pkg/client"
	"github.com/siderolabs/omni/client/pkg/infra"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/lxd"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/provider"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/provider/meta"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/version"
)

//go:embed data/icon.svg
var icon []byte

// The service account key is read from the environment only, never from a flag
// default: cobra prints flag defaults in --help, and argv is visible in ps.
const serviceAccountKeyEnv = "OMNI_SERVICE_ACCOUNT_KEY"

var cfg struct {
	omniEndpoint          string
	serviceAccountKeyFile string
	providerName          string
	providerDescription   string
	lxd                   lxd.Config
	lxdProjects           []string
	memberMemoryReserve   string
	concurrency           uint
	healthCheckInterval   time.Duration
	debug                 bool
}

var rootCmd = &cobra.Command{
	Use:          version.Name,
	Short:        "Sidero Omni infrastructure provider for LXD",
	Version:      fmt.Sprintf("%s (%s)", version.Tag, version.SHA),
	SilenceUsage: true,
	Args:         cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return run(cmd.Context())
	},
}

func init() {
	flags := rootCmd.Flags()

	flags.StringVar(&cfg.omniEndpoint, "omni-api-endpoint", os.Getenv("OMNI_ENDPOINT"),
		"Omni API endpoint, for example http://127.0.0.1:8080 (env OMNI_ENDPOINT)")
	flags.StringVar(&cfg.serviceAccountKeyFile, "omni-service-account-key-file", os.Getenv("OMNI_SERVICE_ACCOUNT_KEY_FILE"),
		"file with the infra provider service account key; otherwise "+serviceAccountKeyEnv+" is used (env OMNI_SERVICE_ACCOUNT_KEY_FILE)")
	flags.StringVar(&meta.ProviderID, "id", envOr("PROVIDER_ID", meta.ProviderID),
		"infra provider ID, as created with omnictl infraprovider create (env PROVIDER_ID)")
	flags.StringVar(&cfg.providerName, "provider-name", "LXD", "provider name shown in Omni")
	flags.StringVar(&cfg.providerDescription, "provider-description", "Talos VMs on Canonical LXD", "provider description shown in Omni")

	flags.StringVar(&cfg.lxd.URL, "lxd-url", os.Getenv("LXD_URL"), "LXD API URL, for example https://10.160.238.1:8443 (env LXD_URL)")
	flags.StringVar(&cfg.lxd.ClientCertFile, "lxd-client-cert", os.Getenv("LXD_CLIENT_CERT_FILE"), "LXD client certificate file (env LXD_CLIENT_CERT_FILE)")
	flags.StringVar(&cfg.lxd.ClientKeyFile, "lxd-client-key", os.Getenv("LXD_CLIENT_KEY_FILE"), "LXD client key file (env LXD_CLIENT_KEY_FILE)")
	flags.StringVar(&cfg.lxd.ServerCertFile, "lxd-server-cert", os.Getenv("LXD_SERVER_CERT_FILE"), "LXD server certificate file to pin (env LXD_SERVER_CERT_FILE)")
	flags.StringSliceVar(&cfg.lxdProjects, "lxd-projects", splitList(os.Getenv("LXD_PROJECTS")),
		"LXD projects machine classes may use, comma-separated (env LXD_PROJECTS)")

	// Steps never block for long (imports run in the background), so a few workers let
	// a whole machine set provision at once.
	flags.StringVar(&cfg.memberMemoryReserve, "member-memory-reserve", envOr("MEMBER_MEMORY_RESERVE", "0"),
		"RAM that VM memory limits must leave free on each cluster member, for example 16GiB; 0 lets LXD place VMs (env MEMBER_MEMORY_RESERVE)")

	flags.UintVar(&cfg.concurrency, "concurrency", 4, "machine requests handled in parallel")
	flags.DurationVar(&cfg.healthCheckInterval, "health-check-interval", 30*time.Second, "interval of the LXD health check reported to Omni")
	flags.BoolVar(&cfg.debug, "debug", false, "enable debug logging")
}

func run(ctx context.Context) error {
	logger, err := newLogger(cfg.debug)
	if err != nil {
		return err
	}

	defer logger.Sync() //nolint:errcheck

	if cfg.omniEndpoint == "" {
		return errors.New("--omni-api-endpoint (or OMNI_ENDPOINT) is required")
	}

	serviceAccountKey, err := readServiceAccountKey()
	if err != nil {
		return err
	}

	memoryReserve, err := units.ParseByteSizeString(cfg.memberMemoryReserve)
	if err != nil {
		return fmt.Errorf("--member-memory-reserve: %w", err)
	}

	cfg.lxd.UserAgent = version.Name + "/" + version.Tag

	lxdClient, err := lxd.Connect(ctx, cfg.lxd)
	if err != nil {
		return err
	}

	provisioner, err := provider.NewProvisioner(lxdClient, provider.Options{
		ProviderID:          meta.ProviderID,
		AllowedProjects:     cfg.lxdProjects,
		MemberMemoryReserve: memoryReserve,
	})
	if err != nil {
		return err
	}

	// Fail at startup rather than report every request as failed later.
	if err = provisioner.HealthCheck(ctx); err != nil {
		return err
	}

	ip, err := infra.NewProvider(meta.ProviderID, provisioner, infra.ProviderConfig{
		Name:        cfg.providerName,
		Description: cfg.providerDescription,
		Icon:        base64.RawStdEncoding.EncodeToString(icon),
		Schema:      provider.Schema,
	})
	if err != nil {
		return fmt.Errorf("create infra provider: %w", err)
	}

	logger.Info("starting infra provider",
		zap.String("id", meta.ProviderID),
		zap.String("version", version.Tag),
		zap.String("omni", cfg.omniEndpoint),
		zap.String("lxd", cfg.lxd.URL),
		zap.Strings("projects", cfg.lxdProjects),
		zap.Int64("member_memory_reserve_bytes", memoryReserve),
	)

	// WithEncodeRequestIDsIntoTokens is deliberately absent: the join config is baked
	// into the image schematic, which the SDK forbids from carrying a request ID.
	// mapUUID links the machine to its request instead.
	if err = ip.Run(ctx, logger,
		infra.WithOmniEndpoint(cfg.omniEndpoint),
		infra.WithClientOptions(client.WithServiceAccount(serviceAccountKey)),
		infra.WithConcurrency(cfg.concurrency),
		infra.WithHealthCheckFunc(provisioner.HealthCheck),
		infra.WithHealthCheckInterval(cfg.healthCheckInterval),
		infra.WithVersion(version.Tag),
	); err != nil {
		return fmt.Errorf("run infra provider: %w", err)
	}

	return nil
}

func readServiceAccountKey() (string, error) {
	if cfg.serviceAccountKeyFile != "" {
		data, err := os.ReadFile(cfg.serviceAccountKeyFile)
		if err != nil {
			return "", fmt.Errorf("read service account key: %w", err)
		}

		return strings.TrimSpace(string(data)), nil
	}

	if key := os.Getenv(serviceAccountKeyEnv); key != "" {
		return key, nil
	}

	return "", errors.New("set " + serviceAccountKeyEnv + " or --omni-service-account-key-file")
}

func newLogger(debug bool) (*zap.Logger, error) {
	config := zap.NewProductionConfig()
	if debug {
		config.Level.SetLevel(zapcore.DebugLevel)
	}

	logger, err := config.Build(zap.AddStacktrace(zapcore.ErrorLevel))
	if err != nil {
		return nil, fmt.Errorf("create logger: %w", err)
	}

	return logger, nil
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

func splitList(value string) []string {
	var out []string

	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}

	return out
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	err := rootCmd.ExecuteContext(ctx)

	cancel()

	if err != nil {
		os.Exit(1)
	}
}
