package k8s

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pollInterval = 10 * time.Millisecond

func kubeconfig(server string) []byte {
	return kubeconfigWithCA(server, "")
}

// kubeconfigWithCA returns a kubeconfig whose cluster has the given extra field, e.g. a certificate-authority path.
func kubeconfigWithCA(server, caField string) []byte {
	return []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: ` + server + `
    ` + caField + `
contexts:
- name: test
  context:
    cluster: test
current-context: test
`)
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, b, 0644))
}

func TestGetRESTConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	b := kubeconfig("https://one.example.com")
	writeFile(t, path, b)

	cfg, hashes, err := GetRESTConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "https://one.example.com", cfg.Host)
	assert.Equal(t, map[string][32]byte{path: sha256.Sum256(b)}, hashes, "hash must cover the exact bytes the config was built from")
}

func TestGetRESTConfigInlineCA(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	b := kubeconfigWithCA("https://one.example.com", "certificate-authority-data: Y2E=")
	writeFile(t, path, b)

	cfg, hashes, err := GetRESTConfig(path)
	require.NoError(t, err)
	assert.Equal(t, []byte("ca"), cfg.CAData)
	assert.Empty(t, cfg.CAFile)
	assert.Equal(t, map[string][32]byte{path: sha256.Sum256(b)}, hashes, "an inline CA changes the kubeconfig bytes, so only the kubeconfig is watched")
}

// A relative CA path must resolve against the kubeconfig's directory, not the working directory, and the CA must be inlined so the client trusts exactly the hashed bytes.
func TestGetRESTConfigCAFile(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	writeFile(t, caPath, []byte("ca-v1"))
	path := filepath.Join(dir, "kubeconfig.yaml")
	b := kubeconfigWithCA("https://one.example.com", "certificate-authority: ca.crt")
	writeFile(t, path, b)
	t.Chdir(t.TempDir())

	cfg, hashes, err := GetRESTConfig(path)
	require.NoError(t, err)
	assert.Equal(t, []byte("ca-v1"), cfg.CAData)
	assert.Empty(t, cfg.CAFile)
	assert.Equal(t, map[string][32]byte{
		path:   sha256.Sum256(b),
		caPath: sha256.Sum256([]byte("ca-v1")),
	}, hashes)
}

func TestGetRESTConfigCAFileErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, caPath string)
	}{
		{
			name:  "missing",
			setup: func(t *testing.T, caPath string) {},
		},
		{
			name: "empty",
			setup: func(t *testing.T, caPath string) {
				writeFile(t, caPath, nil)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, filepath.Join(dir, "ca.crt"))
			path := filepath.Join(dir, "kubeconfig.yaml")
			writeFile(t, path, kubeconfigWithCA("https://one.example.com", "certificate-authority: ca.crt"))

			_, _, err := GetRESTConfig(path)
			assert.Error(t, err)
		})
	}
}

func TestWaitForFilesChangeCAFile(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	writeFile(t, caPath, []byte("ca-v1"))
	path := filepath.Join(dir, "kubeconfig.yaml")
	writeFile(t, path, kubeconfigWithCA("https://one.example.com", "certificate-authority: ca.crt"))
	_, loadedHashes, err := GetRESTConfig(path)
	require.NoError(t, err)

	writeFile(t, caPath, []byte("ca-v2"))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.True(t, WaitForFilesChange(ctx, loadedHashes, pollInterval, func(err error) {
		t.Errorf("unexpected read error: %s", err)
	}), "a CA file change must be detected even though the kubeconfig bytes are unchanged")
}

func TestGetRESTConfigInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	writeFile(t, path, []byte("not: [valid"))

	_, _, err := GetRESTConfig(path)
	assert.Error(t, err)
}

func TestWaitForFilesChange(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(t *testing.T, path string)
		wantChanged bool
	}{
		{
			name: "content changed",
			mutate: func(t *testing.T, path string) {
				writeFile(t, path, kubeconfig("https://two.example.com"))
			},
			wantChanged: true,
		},
		{
			name: "rewritten with identical content",
			mutate: func(t *testing.T, path string) {
				writeFile(t, path, kubeconfig("https://one.example.com"))
			},
			wantChanged: false,
		},
		{
			name:        "unchanged",
			mutate:      func(t *testing.T, path string) {},
			wantChanged: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
			writeFile(t, path, kubeconfig("https://one.example.com"))
			_, loadedHashes, err := GetRESTConfig(path)
			require.NoError(t, err)

			tc.mutate(t, path)

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			changed := WaitForFilesChange(ctx, loadedHashes, pollInterval, func(err error) {
				t.Errorf("unexpected read error: %s", err)
			})
			assert.Equal(t, tc.wantChanged, changed)
		})
	}
}

// Secret volumes update by atomically swapping the ..data symlink, so the watched path never changes but its target does.
func TestWaitForFilesChangeSecretVolumeSymlinkSwap(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "..2026_01_01_00_00_00.000000001")
	second := filepath.Join(dir, "..2026_01_01_00_01_00.000000002")
	require.NoError(t, os.Mkdir(first, 0755))
	require.NoError(t, os.Mkdir(second, 0755))
	writeFile(t, filepath.Join(first, "kubeconfig.yaml"), kubeconfig("https://one.example.com"))
	writeFile(t, filepath.Join(second, "kubeconfig.yaml"), kubeconfig("https://two.example.com"))

	data := filepath.Join(dir, "..data")
	require.NoError(t, os.Symlink(filepath.Base(first), data))
	path := filepath.Join(dir, "kubeconfig.yaml")
	require.NoError(t, os.Symlink(filepath.Join("..data", "kubeconfig.yaml"), path))

	_, loadedHashes, err := GetRESTConfig(path)
	require.NoError(t, err)

	tmp := filepath.Join(dir, "..data_tmp")
	require.NoError(t, os.Symlink(filepath.Base(second), tmp))
	require.NoError(t, os.Rename(tmp, data))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.True(t, WaitForFilesChange(ctx, loadedHashes, pollInterval, func(err error) {
		t.Errorf("unexpected read error: %s", err)
	}))
}

func TestWaitForFilesChangeRetriesReadErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	writeFile(t, path, kubeconfig("https://one.example.com"))
	_, loadedHashes, err := GetRESTConfig(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))

	var readErrors atomic.Int32
	onError := func(err error) {
		if readErrors.Add(1) == 1 {
			writeFile(t, path, kubeconfig("https://two.example.com"))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.True(t, WaitForFilesChange(ctx, loadedHashes, pollInterval, onError))
	assert.GreaterOrEqual(t, readErrors.Load(), int32(1))
}

func TestWaitForFilesChangeStopsOnCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	writeFile(t, path, kubeconfig("https://one.example.com"))
	_, loadedHashes, err := GetRESTConfig(path)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.False(t, WaitForFilesChange(ctx, loadedHashes, time.Hour, func(error) {}))
}
