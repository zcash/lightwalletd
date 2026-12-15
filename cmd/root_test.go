// Copyright (c) 2019-2020 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zcash/lightwalletd/common"
)

func TestFileExists(t *testing.T) {
	if fileExists("nonexistent-file") {
		t.Fatal("fileExists unexpected success")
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
