// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"golang.org/x/exp/slices"

	"github.com/btcsuite/btcd/rpcclient"
	grpc_middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	grpc_recovery "github.com/grpc-ecosystem/go-grpc-middleware/recovery"
	grpc_prometheus "github.com/grpc-ecosystem/go-grpc-prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"

	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/common/logging"
	"github.com/zcash/lightwalletd/frontend"
	"github.com/zcash/lightwalletd/pqaddress"
	"github.com/zcash/lightwalletd/walletrpc"
)

var cfgFile string
var logger = logrus.New()

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "lightwalletd",
	Short: "Lightwalletd is a backend service to the Zcash blockchain",
	Long: `Lightwalletd is a backend service that provides a 
         bandwidth-efficient interface to the Zcash blockchain`,
	Run: func(cmd *cobra.Command, args []string) {
		opts := &common.Options{
			GRPCBindAddr:             viper.GetString("grpc-bind-addr"),
			GRPCLogging:              viper.GetBool("grpc-logging-insecure"),
			GRPCMaxConcurrentStreams: viper.GetUint64("grpc-max-concurrent-streams"),
			MaxConcurrentBlockRange:  viper.GetUint64("max-concurrent-blockrange"),
			ClientStreamIdleTimeout:  viper.GetUint64("client-stream-idle-timeout"),
			MaxConcurrentSendTxMiB:   viper.GetUint64("max-concurrent-sendtx-mib"),
			MaxConcurrentRecv:        viper.GetUint64("max-concurrent-recv"),
			MaxStreamRPCs:            viper.GetUint64("max-concurrent-stream-rpcs"),
			MaxStreamRPCsPerIP:       viper.GetUint64("max-concurrent-stream-rpcs-per-ip"),
			HTTPBindAddr:             viper.GetString("http-bind-addr"),
			TLSCertPath:              viper.GetString("tls-cert"),
			TLSKeyPath:               viper.GetString("tls-key"),
			LogLevel:                 viper.GetUint64("log-level"),
			LogFile:                  viper.GetString("log-file"),
			ZcashConfPath:            viper.GetString("zcash-conf-path"),
			RPCUser:                  viper.GetString("rpcuser"),
			RPCPassword:              viper.GetString("rpcpassword"),
			RPCHost:                  viper.GetString("rpchost"),
			RPCPort:                  viper.GetString("rpcport"),
			NoBackendCheck:           viper.GetBool("no-backend-check"),
			NoTLSVeryInsecure:        viper.GetBool("no-tls-very-insecure"),
			GenCertVeryInsecure:      viper.GetBool("gen-cert-very-insecure"),
			DataDir:                  viper.GetString("data-dir"),
			Redownload:               viper.GetBool("redownload"),
			NoCache:                  viper.GetBool("nocache"),
			SyncFromHeight:           viper.GetInt("sync-from-height"),
			PingEnable:               viper.GetBool("ping-very-insecure"),
			Darkside:                 viper.GetBool("darkside-very-insecure"),
			DarksideTimeout:          viper.GetUint64("darkside-timeout"),
		}

		// Log viper's view rather than opts, which holds the RPC password.
		settings := viper.AllSettings()
		delete(settings, "rpcpassword")
		common.Log.Debugf("Options: %v\n", settings)

		err := ensureLogFile(opts.LogFile)
		if err == nil {
			err = checkRequiredFiles(opts, fileExists)
		}
		if err != nil {
			os.Stderr.WriteString(fmt.Sprintf("\n  ** %s\n\n", err))
			common.Log.Fatal(err)
		}

		// Start server and block, or exit
		if err := startServer(opts); err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
			}).Fatal("couldn't create server")
		}
	},
}

func fileExists(filename string) bool {
	info, err := os.Stat(filename)
	if err != nil {
		return false
	}
	return !info.IsDir()
}

// ensureLogFile creates the log file if it does not exist yet and verifies it
// can be opened for appending, so that a bad or unwritable --log-file is
// reported before startup, with the reason and the flag to change. An empty
// path means no log file (startServer then logs to stderr).
func ensureLogFile(path string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("cannot open log file %q (%v); set --log-file to a writable file path", path, err)
	}
	f.Close()
	if !fileExists(path) {
		return fmt.Errorf("log file %q is not a regular file; set --log-file to a writable file path", path)
	}
	return nil
}

// checkRequiredFiles returns an error for the first file that opts needs but
// that does not exist. The message names the flags that control the file, so
// an operator who relied on a default path (such as ./zcash.conf) knows what to
// set. exists is fileExists, except in tests.
func checkRequiredFiles(opts *common.Options, exists func(string) bool) error {
	rpcFlagsComplete := opts.RPCUser != "" && opts.RPCPassword != "" &&
		opts.RPCHost != "" && opts.RPCPort != ""
	if !opts.Darkside && !rpcFlagsComplete && !exists(opts.ZcashConfPath) {
		return fmt.Errorf("RPC config file %q does not exist; set --zcash-conf-path "+
			"to your zebrad.toml (or zcash.conf), or pass all of --rpchost, --rpcport, "+
			"--rpcuser and --rpcpassword", opts.ZcashConfPath)
	}
	if opts.NoTLSVeryInsecure || opts.GenCertVeryInsecure {
		return nil
	}
	tlsFiles := []struct{ what, path, flag string }{
		{"TLS certificate", opts.TLSCertPath, "--tls-cert"},
		{"TLS key", opts.TLSKeyPath, "--tls-key"},
	}
	for _, f := range tlsFiles {
		if !exists(f.path) {
			return fmt.Errorf("%s %q does not exist; set %s (TLS needs both --tls-cert "+
				"and --tls-key), or, for testing only, use --gen-cert-very-insecure or "+
				"--no-tls-very-insecure", f.what, f.path, f.flag)
		}
	}
	return nil
}

// createDataDirs creates the data directory and its db subdirectory. Its error
// names --data-dir and the cause: the default, /var/lib/lightwalletd, is often
// not writable by the user running lightwalletd.
func createDataDirs(dataDir, dbPath string) error {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return fmt.Errorf("can't create data directory %q (%v); set --data-dir to a "+
			"writable directory", dataDir, err)
	}
	if err := os.MkdirAll(dbPath, 0755); err != nil {
		return fmt.Errorf("can't create db directory %q (%v); set --data-dir to a "+
			"writable directory", dbPath, err)
	}
	return nil
}

// serverOptions returns the gRPC options common to the TLS and plaintext
// servers. MaxConcurrentStreams is the important one: unset, gRPC omits
// SETTINGS_MAX_CONCURRENT_STREAMS from the connection preface, telling every
// client it may open as many streams as it likes.
// recoveryOption fails the one request whose handler panicked, instead of
// letting the panic end the process.
var recoveryOption = grpc_recovery.WithRecoveryHandlerContext(
	func(ctx context.Context, p any) error {
		common.Log.Errorf("panic in gRPC handler: %v\n%s", p, debug.Stack())
		return status.Error(codes.Internal, "internal error")
	})

func serverOptions(opts *common.Options) []grpc.ServerOption {
	serverOpts := []grpc.ServerOption{
		grpc.ForceServerCodecV2(frontend.NewBoundedCodec()),
		grpc.StatsHandler(&connStatsHandler{}),
		grpc.StreamInterceptor(
			grpc_middleware.ChainStreamServer(
				grpc_recovery.StreamServerInterceptor(recoveryOption),
				idleStreamInterceptor(time.Duration(opts.ClientStreamIdleTimeout)*time.Second),
				grpc_prometheus.StreamServerInterceptor,
				streamLimitInterceptor(opts.MaxStreamRPCs, opts.MaxStreamRPCsPerIP),
				sendTimeoutInterceptor(streamSendTimeout)),
		),
		grpc.UnaryInterceptor(grpc_middleware.ChainUnaryServer(
			grpc_recovery.UnaryServerInterceptor(recoveryOption),
			logging.LogInterceptor,
			grpc_prometheus.UnaryServerInterceptor),
		),
	}
	if opts.GRPCMaxConcurrentStreams > 0 {
		serverOpts = append(serverOpts,
			grpc.MaxConcurrentStreams(uint32(opts.GRPCMaxConcurrentStreams)))
	}
	// Darkside stages hex-encoded blocks, which can exceed maxRecvMsgSize.
	if !opts.Darkside {
		serverOpts = append(serverOpts, grpc.MaxRecvMsgSize(maxRecvMsgSize))
		if opts.MaxConcurrentRecv > 0 {
			serverOpts = append(serverOpts,
				newRecvLimiter(opts.MaxConcurrentRecv).serverOptions()...)
		}
	}
	return serverOpts
}

// detectBackend returns the backend node's name, given its subversion string, or
// "" if it isn't one we recognize. Zakura is checked first because it can also
// carry another node's token, such as "/Zakura:x.y.z/MagicBean:6.3.0/".
func detectBackend(subver string) string {
	switch {
	case strings.Contains(subver, "/Zakura:"):
		return "zakura"
	case strings.Contains(subver, "/Zebra:"):
		return "zebrad"
	case strings.Contains(subver, "/MagicBean:"):
		return "zcashd"
	}
	return ""
}

func startServer(opts *common.Options) error {
	if opts.LogFile != "" {
		// instead write parsable logs for logstash/splunk/etc
		output, err := os.OpenFile(opts.LogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
				"path":  opts.LogFile,
			}).Fatal("couldn't open log file; set --log-file to a writable file path")
		}
		defer output.Close()
		logger.SetOutput(output)
		logger.SetFormatter(&logrus.JSONFormatter{})
	}

	logger.SetLevel(logrus.Level(opts.LogLevel))

	logging.LogToStderr = opts.GRPCLogging

	common.Log.WithFields(logrus.Fields{
		"gitCommit": common.GitCommit,
		"buildDate": common.BuildDate,
		"buildUser": common.BuildUser,
	}).Infof("Starting lightwalletd process version %s", common.Version)

	if limit := common.SetMemoryLimit(); limit > 0 {
		common.Log.Infof("Set Go soft memory limit to %d bytes from the cgroup limit", limit)
	}

	// gRPC initialization
	serverOpts := serverOptions(opts)

	if opts.NoTLSVeryInsecure {
		common.Log.Warningln("Starting insecure no-TLS (plaintext) server")
		fmt.Println("Starting insecure server")
	} else {
		var transportCreds credentials.TransportCredentials
		if opts.GenCertVeryInsecure {
			common.Log.Warning("Certificate and key not provided, generating self signed values")
			fmt.Println("Starting insecure self-certificate server")
			tlsCert := common.GenerateCerts()
			transportCreds = credentials.NewServerTLSFromCert(tlsCert)
		} else {
			var err error
			transportCreds, err = credentials.NewServerTLSFromFile(opts.TLSCertPath, opts.TLSKeyPath)
			if err != nil {
				common.Log.WithFields(logrus.Fields{
					"cert_file": opts.TLSCertPath,
					"key_path":  opts.TLSKeyPath,
					"error":     err,
				}).Fatal("couldn't load TLS credentials; check the files given by --tls-cert " +
					"and --tls-key, or, for testing only, use --gen-cert-very-insecure or " +
					"--no-tls-very-insecure")
			}
		}
		serverOpts = append(serverOpts, grpc.Creds(transportCreds))
	}
	server := grpc.NewServer(serverOpts...)
	grpc_prometheus.EnableHandlingTimeHistogram()
	grpc_prometheus.Register(server)
	go startHTTPServer(opts)

	// Enable reflection for debugging
	if opts.LogLevel >= uint64(logrus.WarnLevel) {
		reflection.Register(server)
	}

	// Initialize Zcash RPC client. Right now (Jan 2018) this is only for
	// sending transactions, but in the future it could back a different type
	// of block streamer.

	var chainName string
	var connCfg *rpcclient.ConnConfig
	var err error
	if opts.Darkside {
		chainName = "darkside"
	} else {
		if opts.RPCUser != "" && opts.RPCPassword != "" && opts.RPCHost != "" && opts.RPCPort != "" {
			connCfg = frontend.ConnConfigFromFlags(opts)
		} else {
			connCfg, err = frontend.ConnConfigFromConf(opts.ZcashConfPath)
		}
		if err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
			}).Fatal("setting up RPC connection to zebrad or zcashd")
		}
		_, err = rpcclient.New(connCfg, nil)
		if err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
			}).Fatal("setting up RPC connection to zebrad or zcashd")
		}
		// Indirect function for test mocking (so unit tests can talk to stub functions).
		common.RawRequest, err = frontend.NewContextRawRequest(connCfg)
		if err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
			}).Fatal("setting up RPC connection to zebrad or zcashd")
		}

		// Ensure that we can communicate with zcashd
		common.FirstRPC()

		getLightdInfo, err := common.GetLightdInfo()
		if err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
			}).Fatal("getting initial information from zebrad or zcashd")
		}
		common.Log.Info("Got sapling height ", getLightdInfo.SaplingActivationHeight,
			" block height ", getLightdInfo.BlockHeight,
			" chain ", getLightdInfo.ChainName,
			" branchID ", getLightdInfo.ConsensusBranchId)
		chainName = getLightdInfo.ChainName

		subver := getLightdInfo.ZcashdSubversion
		backend := detectBackend(subver)
		common.NodeName = backend
		if backend == "" {
			common.NodeName = "unknown" // only with --no-backend-check
		}

		// Verify that the backend is one we know how to talk to and, for
		// zcashd, that the required experimental features are enabled.
		// --no-backend-check skips all of this, allowing lightwalletd to
		// connect to any node that speaks the expected RPCs.
		if opts.NoBackendCheck {
			common.Log.Warn("--no-backend-check given; not verifying the backend, subversion ", subver)
		} else {
			switch backend {
			case "zebrad", "zakura":
				common.Log.Info("Detected ", backend, " backend; skipping experimental feature check")

			case "zcashd":
				result, rpcErr := common.RawRequest(context.Background(), "getexperimentalfeatures", []json.RawMessage{})
				if rpcErr != nil {
					common.Log.Fatalf("zcashd backend detected but getexperimentalfeatures RPC failed: %s", rpcErr.Error())
				}

				var feats []string
				if err := json.Unmarshal(result, &feats); err != nil {
					common.Log.Info("failed to decode getexperimentalfeatures reply: %w", err)
				}

				switch {
				case slices.Contains(feats, "lightwalletd"):
				case slices.Contains(feats, "insightexplorer"):
				default:
					common.Log.Fatal(
						"zcashd is running without the required experimental feature enabled; " +
							"enable 'lightwalletd' or 'insightexplorer'")
				}

			default:
				common.Log.Fatalf("unsupported backend subversion %q (expected zebrad, zakura, or the "+
					"deprecated zcashd); use --no-backend-check to connect anyway", subver)
			}
		}

		// Learn whether the node accepts post-quantum (PQ) addresses, and
		// keep checking, since the node may restart with another build.
		common.SetPQSupport(pqaddress.HRPForChain(chainName), false)
		if err := common.ProbePQSupport(context.Background(), chainName); err != nil {
			common.Log.Warn("PQ address support probe failed, will retry: ", err)
		}
		pqHRP, pqSupported := common.PQSupport()
		common.Log.Info("PQ address support ", pqSupported, ", prefix ", pqHRP)
		go common.PQProbeLoop(chainName)
	}

	dbPath := filepath.Join(opts.DataDir, "db")
	if opts.Darkside {
		os.RemoveAll(filepath.Join(dbPath, chainName))
	}

	// Temporary, because PR 320 put the db files in the wrong place
	// (one level too high, directly in "db/" instead of "db/chainname"),
	// so delete them if they're present. This can be removed sometime.
	os.Remove(filepath.Join(dbPath, "blocks"))
	os.Remove(filepath.Join(dbPath, "blocks-corrupted"))
	os.Remove(filepath.Join(dbPath, "lengths"))
	os.Remove(filepath.Join(dbPath, "lengths-corrupted"))

	if err := createDataDirs(opts.DataDir, dbPath); err != nil {
		os.Stderr.WriteString(fmt.Sprintf("\n  ** %s\n\n", err))
		os.Exit(1)
	}
	var cache *common.BlockCache
	if opts.NoCache {
		lengthsName, blocksName := common.DbFileNames(dbPath, chainName)
		os.Remove(lengthsName)
		os.Remove(blocksName)
		os.Remove(common.DbVersionFileName(dbPath, chainName))
	} else {
		syncFromHeight := opts.SyncFromHeight
		if opts.Redownload {
			syncFromHeight = 0
		}
		// Previously, we started the cache at the Sapling activation height,
		// because earlier blocks weren't relevant; now we start at height 0.
		cache = common.NewBlockCache(dbPath, chainName, 0, syncFromHeight)
	}
	if !opts.Darkside {
		if !opts.NoCache {
			go common.BlockIngestor(cache, 0 /*loop forever*/)
		}
	} else {
		// Darkside wants to control starting the block ingestor.
		common.DarksideInit(cache, int(opts.DarksideTimeout))
	}

	// Compact transaction service initialization
	{
		service, err := frontend.NewLwdStreamer(cache, chainName, opts.PingEnable,
			opts.MaxConcurrentBlockRange, opts.MaxConcurrentSendTxMiB<<20)
		if err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
			}).Fatal("couldn't create backend")
		}
		walletrpc.RegisterCompactTxStreamerServer(server, service)
	}
	if opts.Darkside {
		service, err := frontend.NewDarksideStreamer(cache)
		if err != nil {
			common.Log.WithFields(logrus.Fields{
				"error": err,
			}).Fatal("couldn't create backend")
		}
		walletrpc.RegisterDarksideStreamerServer(server, service)
	}

	common.Log.Infof("Starting gRPC server on %s", opts.GRPCBindAddr)

	// Start listening
	listener, err := net.Listen("tcp", opts.GRPCBindAddr)
	if err != nil {
		common.Log.WithFields(logrus.Fields{
			"bind_addr": opts.GRPCBindAddr,
			"error":     err,
		}).Fatal("couldn't create listener; set --grpc-bind-addr to a free host:port")
	}

	// Signal handler for graceful stops
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		s := <-signals
		if cache != nil {
			cache.Sync()
		}
		common.Log.WithFields(logrus.Fields{
			"signal": s.String(),
		}).Info("caught signal, stopping gRPC server")
		os.Exit(1)
	}()

	err = server.Serve(listener)
	if err != nil {
		common.Log.WithFields(logrus.Fields{
			"error": err,
		}).Fatal("gRPC server exited")
	}
	return nil
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func init() {
	rootCmd.AddCommand(versionCmd)
	cobra.OnInitialize(initConfig)
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is current directory, lightwalletd.yaml)")
	rootCmd.Flags().String("http-bind-addr", "127.0.0.1:9068", "the address to listen for http on")
	rootCmd.Flags().String("grpc-bind-addr", "127.0.0.1:9067", "the address to listen for grpc on")
	rootCmd.Flags().Bool("grpc-logging-insecure", false, "enable grpc logging to stderr")
	rootCmd.Flags().Uint("grpc-max-concurrent-streams", 100, "max concurrent grpc streams per client connection (0 for unlimited)")
	rootCmd.Flags().Uint("max-concurrent-blockrange", 200, "max block-range requests served at once, server-wide (0 for unlimited)")
	rootCmd.Flags().Uint("client-stream-idle-timeout", 30, "seconds a client-streaming RPC may stall before it is cancelled (0 to disable)")
	rootCmd.Flags().Uint("max-concurrent-recv", 32, "max requests being received at once, server-wide (0 for unlimited)")
	rootCmd.Flags().Uint("max-concurrent-sendtx-mib", 16, "max transaction data, in MiB, that SendTransaction handles at once, server-wide (0 for unlimited)")
	rootCmd.Flags().Uint("max-concurrent-stream-rpcs", 400, "max active streaming RPCs server-wide, excluding block ranges (0 for unlimited)")
	rootCmd.Flags().Uint("max-concurrent-stream-rpcs-per-ip", 0, "max active streaming RPCs per TCP peer IP, excluding block ranges (0 to disable, clients behind a proxy share its IP)")
	rootCmd.Flags().String("tls-cert", "./cert.pem", "the path to a TLS certificate")
	rootCmd.Flags().String("tls-key", "./cert.key", "the path to a TLS key file")
	rootCmd.Flags().Int("log-level", int(logrus.InfoLevel), "log level (logrus 1-7)")
	rootCmd.Flags().String("log-file", "./server.log", "log file to write to")
	rootCmd.Flags().String("zcash-conf-path", "./zcash.conf", "conf file to pull RPC creds from")
	rootCmd.Flags().String("rpcuser", "", "RPC user name")
	rootCmd.Flags().String("rpcpassword", "", "RPC password")
	rootCmd.Flags().String("rpchost", "", "RPC host")
	rootCmd.Flags().String("rpcport", "", "RPC host port")
	rootCmd.Flags().Bool("no-backend-check", false, "don't verify that the backend node is zebrad, zakura or zcashd; connect to any node")
	rootCmd.Flags().Bool("no-tls-very-insecure", false, "run without the required TLS certificate, only for debugging, DO NOT use in production")
	rootCmd.Flags().Bool("gen-cert-very-insecure", false, "run with self-signed TLS certificate, only for debugging, DO NOT use in production")
	rootCmd.Flags().Bool("redownload", false, "re-fetch all blocks from zebrad or zcashd; reinitialize local cache files")
	rootCmd.Flags().Bool("nocache", false, "don't maintain a compact blocks disk cache (to reduce storage)")
	rootCmd.Flags().Int("sync-from-height", -1, "re-fetch blocks from zebrad or zcashd, starting at this height")
	rootCmd.Flags().String("data-dir", "/var/lib/lightwalletd", "data directory (such as db)")
	rootCmd.Flags().Bool("ping-very-insecure", false, "allow Ping GRPC for testing")
	rootCmd.Flags().Bool("darkside-very-insecure", false, "run with GRPC-controllable mock zebrad for integration testing (shuts down after 30 minutes)")
	rootCmd.Flags().Int("darkside-timeout", 30, "override 30 minute default darkside timeout")
	rootCmd.Flags().String("donation-address", "", "Zcash UA address to accept donations for operating this server")

	viper.BindPFlag("grpc-bind-addr", rootCmd.Flags().Lookup("grpc-bind-addr"))
	viper.SetDefault("grpc-bind-addr", "127.0.0.1:9067")
	viper.BindPFlag("grpc-logging-insecure", rootCmd.Flags().Lookup("grpc-logging-insecure"))
	viper.SetDefault("grpc-logging-insecure", false)
	viper.BindPFlag("grpc-max-concurrent-streams", rootCmd.Flags().Lookup("grpc-max-concurrent-streams"))
	viper.SetDefault("grpc-max-concurrent-streams", 100)
	viper.BindPFlag("max-concurrent-blockrange", rootCmd.Flags().Lookup("max-concurrent-blockrange"))
	viper.SetDefault("max-concurrent-blockrange", 200)
	viper.BindPFlag("client-stream-idle-timeout", rootCmd.Flags().Lookup("client-stream-idle-timeout"))
	viper.SetDefault("client-stream-idle-timeout", 30)
	viper.BindPFlag("max-concurrent-sendtx-mib", rootCmd.Flags().Lookup("max-concurrent-sendtx-mib"))
	viper.SetDefault("max-concurrent-sendtx-mib", 16)
	viper.BindPFlag("max-concurrent-recv", rootCmd.Flags().Lookup("max-concurrent-recv"))
	viper.SetDefault("max-concurrent-recv", 32)
	viper.BindPFlag("max-concurrent-stream-rpcs", rootCmd.Flags().Lookup("max-concurrent-stream-rpcs"))
	viper.SetDefault("max-concurrent-stream-rpcs", 400)
	viper.BindPFlag("max-concurrent-stream-rpcs-per-ip", rootCmd.Flags().Lookup("max-concurrent-stream-rpcs-per-ip"))
	viper.SetDefault("max-concurrent-stream-rpcs-per-ip", 0)
	viper.BindPFlag("http-bind-addr", rootCmd.Flags().Lookup("http-bind-addr"))
	viper.SetDefault("http-bind-addr", "127.0.0.1:9068")
	viper.BindPFlag("tls-cert", rootCmd.Flags().Lookup("tls-cert"))
	viper.SetDefault("tls-cert", "./cert.pem")
	viper.BindPFlag("tls-key", rootCmd.Flags().Lookup("tls-key"))
	viper.SetDefault("tls-key", "./cert.key")
	viper.BindPFlag("log-level", rootCmd.Flags().Lookup("log-level"))
	viper.SetDefault("log-level", int(logrus.InfoLevel))
	viper.BindPFlag("log-file", rootCmd.Flags().Lookup("log-file"))
	viper.SetDefault("log-file", "./server.log")
	viper.BindPFlag("zcash-conf-path", rootCmd.Flags().Lookup("zcash-conf-path"))
	viper.SetDefault("zcash-conf-path", "./zcash.conf")
	viper.BindPFlag("rpcuser", rootCmd.Flags().Lookup("rpcuser"))
	viper.BindPFlag("rpcpassword", rootCmd.Flags().Lookup("rpcpassword"))
	viper.BindPFlag("rpchost", rootCmd.Flags().Lookup("rpchost"))
	viper.BindPFlag("rpcport", rootCmd.Flags().Lookup("rpcport"))
	viper.BindPFlag("no-backend-check", rootCmd.Flags().Lookup("no-backend-check"))
	viper.SetDefault("no-backend-check", false)
	viper.BindPFlag("no-tls-very-insecure", rootCmd.Flags().Lookup("no-tls-very-insecure"))
	viper.SetDefault("no-tls-very-insecure", false)
	viper.BindPFlag("gen-cert-very-insecure", rootCmd.Flags().Lookup("gen-cert-very-insecure"))
	viper.SetDefault("gen-cert-very-insecure", false)
	viper.BindPFlag("redownload", rootCmd.Flags().Lookup("redownload"))
	viper.SetDefault("redownload", false)
	viper.BindPFlag("nocache", rootCmd.Flags().Lookup("nocache"))
	viper.SetDefault("nocache", false)
	viper.BindPFlag("sync-from-height", rootCmd.Flags().Lookup("sync-from-height"))
	viper.SetDefault("sync-from-height", -1)
	viper.BindPFlag("data-dir", rootCmd.Flags().Lookup("data-dir"))
	viper.SetDefault("data-dir", "/var/lib/lightwalletd")
	viper.BindPFlag("ping-very-insecure", rootCmd.Flags().Lookup("ping-very-insecure"))
	viper.SetDefault("ping-very-insecure", false)
	viper.BindPFlag("darkside-very-insecure", rootCmd.Flags().Lookup("darkside-very-insecure"))
	viper.SetDefault("darkside-very-insecure", false)
	viper.BindPFlag("darkside-timeout", rootCmd.Flags().Lookup("darkside-timeout"))
	viper.SetDefault("darkside-timeout", 30)
	viper.BindPFlag("donation-address", rootCmd.Flags().Lookup("donation-address"))

	logger.SetFormatter(&logrus.TextFormatter{
		//DisableColors:          true,
		FullTimestamp:          true,
		DisableLevelTruncation: true,
	})

	onexit := func() {
		fmt.Printf("Lightwalletd died with a Fatal error. Check logfile for details.\n")
	}

	common.Log = logger.WithFields(logrus.Fields{
		"app": "lightwalletd",
	})

	logrus.RegisterExitHandler(onexit)

	// Indirect functions for test mocking (so unit tests can talk to stub functions)
	common.Time.Sleep = time.Sleep
	common.Time.Now = time.Now
	common.Time.After = time.After
}

// initConfig reads in config file and ENV variables if set.
func initConfig() {
	if cfgFile != "" {
		// Use config file from the flag.
		viper.SetConfigFile(cfgFile)
	} else {
		// Look in the current directory for a configuration file
		viper.AddConfigPath(".")
		// Viper auto appends extension to this config name
		// For example, lightwalletd.yml
		viper.SetConfigName("lightwalletd")
	}

	// Replace `-` in config options with `_` for ENV keys
	replacer := strings.NewReplacer("-", "_")
	viper.SetEnvKeyReplacer(replacer)
	viper.AutomaticEnv() // read in environment variables that match
	// If a config file is found, read it in.
	var err error
	if err = viper.ReadInConfig(); err == nil {
		fmt.Println("Using config file:", viper.ConfigFileUsed())
	}

	common.DonationAddress = viper.GetString("donation-address")

	if common.DonationAddress != "" {
		if !strings.HasPrefix(common.DonationAddress, "u") {
			common.Log.Fatal("donation-address must be a Zcash UA address, generate it with a recent wallet")
		}
		if len(common.DonationAddress) > 255 {
			common.Log.Fatal("donation-address must be less than 256 characters")
		}
		common.Log.Info("Instance donation address: ", common.DonationAddress)
	}
}

// metricsReadHeaderTimeout bounds how long a metrics request's headers may
// take to arrive. A variable so tests can shorten it.
var metricsReadHeaderTimeout = 10 * time.Second

// newMetricsServer returns the Prometheus HTTP server with timeouts, so a
// peer that sends a partial request can't hold a connection open forever.
func newMetricsServer(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: metricsReadHeaderTimeout,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}
}

func startHTTPServer(opts *common.Options) {
	if err := newMetricsServer(opts.HTTPBindAddr).ListenAndServe(); err != nil {
		common.Log.Error("metrics HTTP server: ", err)
	}
}
