// Copyright (c) 2019-2020 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestFileExists(t *testing.T) {
	if fileExists("nonexistent-file") {
		t.Fatal("fileExists unexpected success")
	}
	if fileExists("invalid\x00path") {
		t.Fatal("fileExists accepted a path containing a NUL byte")
	}
	// If the path exists but is a directory, should return false
	if fileExists(".") {
		t.Fatal("fileExists unexpected success")
	}
	// The following file should exist, it's what's being tested
	if !fileExists("root.go") {
		t.Fatal("fileExists failed")
	}
}

// startupHelperEnv makes the test binary run startServer instead of the
// tests. It holds the JSON-encoded common.Options.
const startupHelperEnv = "LIGHTWALLETD_STARTUP_HELPER_OPTIONS"

func TestMain(m *testing.M) {
	if raw := os.Getenv(startupHelperEnv); raw != "" {
		var opts common.Options
		if err := json.Unmarshal([]byte(raw), &opts); err != nil {
			fmt.Fprintln(os.Stderr, "bad helper options:", err)
			os.Exit(2)
		}
		if err := startServer(&opts); err != nil {
			fmt.Fprintln(os.Stderr, "startServer:", err)
		}
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// Genesis block hashes as getblockhash returns them. The Regtest hash is the
// one zcashd, Zebra and Zakura share; the wallet pins the same constant.
const (
	regtestGenesis = "029f11d80ef9765602235e1bc9727e3eb6ba20839319f761fee920d63401e327"
	testnetGenesis = "05a60a92d99d85997cce3b87616c089f6124d7342af37106edc76126334a2c38"
)

// startupNode is a JSON-RPC stub of a Zakura node on chain "test" with the
// given genesis block. It accepts PQ addresses with the human-readable part
// hrp only, and fails the block ingestor's requests.
func startupNode(t *testing.T, genesis, hrp string) *httptest.Server {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		var result any
		var rpcErr any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			rpcErr = map[string]any{"code": -32700, "message": err.Error()}
		}
		switch req.Method {
		case "getinfo":
			result = map[string]any{"version": 1, "build": "v1.0.0", "subversion": "/Zakura:1.0.0/"}
		case "getblockchaininfo":
			result = map[string]any{
				"chain": "test", "blocks": 100,
				"bestblockhash": strings.Repeat("00", 31) + "64",
				"consensus":     map[string]any{"chaintip": "00000000", "nextblock": "00000000"},
			}
		case "getblockhash":
			result = genesis
		case "getaddressbalance", "getaddresstxids", "getaddressutxos":
			var arg struct {
				Addresses []string `json:"addresses"`
			}
			if len(req.Params) == 1 && json.Unmarshal(req.Params[0], &arg) == nil &&
				len(arg.Addresses) == 1 && strings.HasPrefix(arg.Addresses[0], hrp+"1") {
				if req.Method == "getaddressbalance" {
					result = map[string]any{"balance": 0, "received": 0}
				} else {
					result = []any{}
				}
			} else {
				rpcErr = map[string]any{"code": -5, "message": "Invalid address"}
			}
		case "z_gettreestate":
			result = map[string]any{
				"height": 100, "hash": strings.Repeat("00", 31) + "64", "time": 1,
				"sapling": map[string]any{"commitments": map[string]any{"finalState": "000000"}},
			}
		default:
			rpcErr = map[string]any{"code": -32601, "message": "Method not found"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "error": rpcErr, "id": 1})
	}))
	t.Cleanup(node.Close)
	return node
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// The genesis block names the network. lightwalletd started against a "test"
// node with the Regtest genesis block files its cache under db/regtest,
// reports "regtest" from GetTreeState and GetLatestTreeState, and serves
// turegtest addresses; against a Testnet node it uses db/test and tutest.
func TestStartupNamesNetworkByGenesis(t *testing.T) {
	if testing.Short() {
		t.Skip("starts lightwalletd in a child process")
	}
	probe := map[string]string{
		"tutest":    "tutest199edqd0q0786fezs2gwwlq5f454jg9cvufydyragzvfppq4qvmtz8063vezrc23g6xmv76mrj85u3pwgwcju8arl",
		"turegtest": "turegtest13eze2anze3pvcsz2ck90h5j9kglaymsea54vfq336zr7zzmfdwxk64k96hz7m5u5ya3ez4yryg07k86uqgrfkxgf",
	}
	for _, tc := range []struct {
		name, genesis, hrp, otherHRP, network string
	}{
		{"regtest", regtestGenesis, "turegtest", "tutest", "regtest"},
		{"testnet", testnetGenesis, "tutest", "turegtest", "test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := startupNode(t, tc.genesis, tc.hrp)
			host, port, err := net.SplitHostPort(node.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			dataDir := t.TempDir()
			grpcAddr := freeAddr(t)
			opts, err := json.Marshal(common.Options{
				GRPCBindAddr: grpcAddr, HTTPBindAddr: freeAddr(t), NoTLSVeryInsecure: true,
				RPCUser: "user", RPCPassword: "password", RPCHost: host, RPCPort: port,
				DataDir: dataDir, SyncFromHeight: -1, LogLevel: 2,
			})
			if err != nil {
				t.Fatal(err)
			}
			child := exec.Command(os.Args[0], "-test.run=^$")
			child.Env = append(os.Environ(), startupHelperEnv+"="+string(opts))
			child.Stderr = os.Stderr
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = child.Process.Kill()
				_ = child.Wait()
			})

			conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			client := walletrpc.NewCompactTxStreamerClient(conn)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			for {
				if _, err = client.GetLightdInfo(ctx, &walletrpc.Empty{}); err == nil || ctx.Err() != nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if err != nil {
				t.Fatalf("lightwalletd did not start: %v", err)
			}

			for _, dir := range []string{"main", "test", "regtest"} {
				_, err := os.Stat(filepath.Join(dataDir, "db", dir, "lengths"))
				if exists := err == nil; exists != (dir == tc.network) {
					t.Errorf("cache directory db/%s exists: %v", dir, exists)
				}
			}
			tree, err := client.GetTreeState(ctx, &walletrpc.BlockID{Height: 100})
			if err != nil || tree.Network != tc.network {
				t.Errorf("GetTreeState: %v, %v; want network %q", tree, err, tc.network)
			}
			latest, err := client.GetLatestTreeState(ctx, &walletrpc.Empty{})
			if err != nil || latest.Network != tc.network {
				t.Errorf("GetLatestTreeState: %v, %v; want network %q", latest, err, tc.network)
			}
			// The cached prefix decides which PQ addresses lightwalletd serves.
			if _, err := client.GetTaddressBalance(ctx, &walletrpc.AddressList{Addresses: []string{probe[tc.hrp]}}); err != nil {
				t.Errorf("a %s address was refused: %v", tc.hrp, err)
			}
			_, err = client.GetTaddressBalance(ctx, &walletrpc.AddressList{Addresses: []string{probe[tc.otherHRP]}})
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("a %s address got %v, want InvalidArgument", tc.otherHRP, err)
			}
		})
	}
}

// Each missing-file error must name the flags that control the file (#286).
func TestCheckRequiredFiles(t *testing.T) {
	const (
		conf = "./zcash.conf"
		cert = "./cert.pem"
		key  = "./cert.key"
	)
	allExist := map[string]bool{conf: true, cert: true, key: true}
	without := func(missing string) map[string]bool {
		m := map[string]bool{}
		for k, v := range allExist {
			m[k] = v
		}
		delete(m, missing)
		return m
	}
	base := func() *common.Options {
		return &common.Options{ZcashConfPath: conf, TLSCertPath: cert, TLSKeyPath: key}
	}
	rpcFlags := func(o *common.Options) {
		o.RPCUser, o.RPCPassword, o.RPCHost, o.RPCPort = "u", "p", "127.0.0.1", "8232"
	}

	tests := []struct {
		name     string
		files    map[string]bool
		setup    func(*common.Options)
		wantErr  bool
		wantText []string
	}{
		{name: "all files present", files: allExist},
		{
			name:     "conf missing",
			files:    without(conf),
			wantErr:  true,
			wantText: []string{conf, "--zcash-conf-path", "--rpchost", "--rpcport", "--rpcuser", "--rpcpassword"},
		},
		{
			name:     "conf missing, RPC flags incomplete",
			files:    without(conf),
			setup:    func(o *common.Options) { rpcFlags(o); o.RPCPassword = "" },
			wantErr:  true,
			wantText: []string{"--zcash-conf-path"},
		},
		{name: "conf missing, all RPC flags given", files: without(conf), setup: rpcFlags},
		{
			name:  "conf missing in darkside mode",
			files: without(conf),
			setup: func(o *common.Options) { o.Darkside = true },
		},
		{
			name:     "TLS certificate missing",
			files:    without(cert),
			wantErr:  true,
			wantText: []string{cert, "--tls-cert", "--gen-cert-very-insecure", "--no-tls-very-insecure"},
		},
		{
			name:     "TLS key missing",
			files:    without(key),
			wantErr:  true,
			wantText: []string{key, "--tls-key"},
		},
		{
			name:  "TLS files missing with --no-tls-very-insecure",
			files: map[string]bool{conf: true},
			setup: func(o *common.Options) { o.NoTLSVeryInsecure = true },
		},
		{
			name:  "TLS files missing with --gen-cert-very-insecure",
			files: map[string]bool{conf: true},
			setup: func(o *common.Options) { o.GenCertVeryInsecure = true },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := base()
			if tt.setup != nil {
				tt.setup(opts)
			}
			err := checkRequiredFiles(opts, func(p string) bool { return tt.files[p] })
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkRequiredFiles() error = %v, wantErr %v", err, tt.wantErr)
			}
			for _, s := range tt.wantText {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not mention %q", err, s)
				}
			}
		})
	}
}

func TestEnsureLogFile(t *testing.T) {
	dir := t.TempDir()

	if err := ensureLogFile(""); err != nil {
		t.Errorf("empty path (no log file) should be accepted: %v", err)
	}

	created := filepath.Join(dir, "server.log")
	if err := ensureLogFile(created); err != nil {
		t.Fatalf("creating a log file in an existing directory: %v", err)
	}
	if !fileExists(created) {
		t.Fatal("log file was not created")
	}
	if err := ensureLogFile(created); err != nil {
		t.Errorf("an existing log file should be accepted: %v", err)
	}

	missingDir := filepath.Join(dir, "no-such-dir", "server.log")
	err := ensureLogFile(missingDir)
	if err == nil || !strings.Contains(err.Error(), "--log-file") ||
		!strings.Contains(err.Error(), "no-such-dir") {
		t.Errorf("missing directory: want an error naming the path and --log-file, got %v", err)
	}

	subdir := filepath.Join(dir, "a-directory")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	err = ensureLogFile(subdir)
	if err == nil || !strings.Contains(err.Error(), "--log-file") {
		t.Errorf("directory as log file: want an error naming --log-file, got %v", err)
	}

	if os.Geteuid() != 0 {
		readOnly := filepath.Join(dir, "readonly.log")
		if err := os.WriteFile(readOnly, []byte("existing\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(readOnly, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(readOnly, 0o644)
		})
		err = ensureLogFile(readOnly)
		if err == nil || !strings.Contains(err.Error(), "--log-file") ||
			!strings.Contains(err.Error(), "readonly.log") {
			t.Errorf("read-only existing log file: want an error naming the path and --log-file, got %v", err)
		}
	}
}

func TestCreateDataDirs(t *testing.T) {
	dir := t.TempDir()

	dataDir := filepath.Join(dir, "data")
	dbPath := filepath.Join(dataDir, "db")
	if err := createDataDirs(dataDir, dbPath); err != nil {
		t.Fatalf("creating fresh data and db directories: %v", err)
	}
	if info, err := os.Stat(dbPath); err != nil || !info.IsDir() {
		t.Fatalf("db directory was not created: %v", err)
	}
	if err := createDataDirs(dataDir, dbPath); err != nil {
		t.Errorf("existing directories should be accepted: %v", err)
	}

	// A regular file where a directory is needed makes MkdirAll fail on
	// every platform, without depending on permissions.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	blockedData := filepath.Join(blocker, "data")
	err := createDataDirs(blockedData, filepath.Join(blockedData, "db"))
	if err == nil || !strings.Contains(err.Error(), "--data-dir") ||
		!strings.Contains(err.Error(), "data directory") {
		t.Errorf("blocked data directory: want an error naming --data-dir, got %v", err)
	}

	dataDir2 := filepath.Join(dir, "data2")
	if err := os.Mkdir(dataDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	blockedDB := filepath.Join(dataDir2, "db")
	if err := os.WriteFile(blockedDB, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err = createDataDirs(dataDir2, blockedDB)
	if err == nil || !strings.Contains(err.Error(), "--data-dir") ||
		!strings.Contains(err.Error(), "db directory") {
		t.Errorf("blocked db directory: want an error naming --data-dir, got %v", err)
	}
}

func TestDetectBackend(t *testing.T) {
	tests := []struct {
		name   string
		subver string
		want   string
	}{
		{"zebrad", "/Zebra:2.1.0/", "zebrad"},
		{"zcashd", "/MagicBean:6.3.0/", "zcashd"},
		{"zakura", "/Zakura:0.1.0/", "zakura"},

		// The leading token is the real node.
		{"zakura advertising zcashd compat", "/Zakura:0.1.0/MagicBean:6.3.0/", "zakura"},
		{"zakura advertising zebra compat", "/Zakura:0.1.0/Zebra:2.1.0/", "zakura"},

		{"empty", "", "unknown"},
		{"unknown node", "/SomeOtherNode:1.0.0/", "unknown"},
		{"name without the BIP 14 colon", "Zakura", "unknown"},
		{"bare MagicBean, no slash-colon form", "MagicBean", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := detectBackend(tt.subver); got != tt.want {
				t.Errorf("detectBackend(%q) = %q, want %q", tt.subver, got, tt.want)
			}
		})
	}
}
