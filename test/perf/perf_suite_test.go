package perf

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	envtestOnce  sync.Once
	envtestCfg   *rest.Config
	envtestEnv   *envtest.Environment
	envtestErr   error
	envtestStart context.CancelFunc
)

// startEnvtest boots a local API server (etcd + kube-apiserver) once for all tier 2
// envtest benchmarks. Failures are tolerated: benchmarks that need envtest skip with
// a helpful message instead of failing, so tier 1 benchmarks always run.
func startEnvtest() {
	logf.SetLogger(zap.New(zap.UseDevMode(true)))
	ctx, cancel := context.WithCancel(context.Background())
	envtestStart = cancel

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	if dir := getFirstFoundEnvTestBinaryDir(); dir != "" {
		testEnv.BinaryAssetsDirectory = dir
	}

	cfg, err := testEnv.Start()
	if err != nil {
		envtestErr = fmt.Errorf("envtest start failed (run 'make setup-envtest' or install binaries into bin/k8s): %w", err)
		cancel()
		return
	}
	envtestCfg = cfg
	envtestEnv = testEnv

	// Create the shared namespace used by all perf fixtures.
	adminClient, err := client.New(cfg, client.Options{})
	if err != nil {
		envtestErr = err
		return
	}
	ns := &corev1.Namespace{ObjectMeta: objectMeta(perfNamespace)}
	if err := adminClient.Create(ctx, ns); err != nil {
		envtestErr = err
	}
}

func stopEnvtest() {
	if envtestStart != nil {
		envtestStart()
	}
	if envtestEnv != nil {
		if err := envtestEnv.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "envtest stop failed: %v\n", err)
		}
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	stopEnvtest()
	os.Exit(code)
}

// requireEnvtest starts envtest lazily on first use and skips the benchmark when the
// API server is unavailable.
func requireEnvtest(b *testing.B) *rest.Config {
	envtestOnce.Do(startEnvtest)
	if envtestErr != nil {
		b.Skipf("envtest unavailable: %v", envtestErr)
	}
	return envtestCfg
}

// getFirstFoundEnvTestBinaryDir locates the envtest binary directory, mirroring the
// helper in internal/controller/suite_test.go.
func getFirstFoundEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}
