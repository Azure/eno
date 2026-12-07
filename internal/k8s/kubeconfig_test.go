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
	return []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: ` + server + `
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

	cfg, hash, err := GetRESTConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "https://one.example.com", cfg.Host)
	assert.Equal(t, sha256.Sum256(b), hash, "hash must cover the exact bytes the config was built from")
}

func TestGetRESTConfigInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	writeFile(t, path, []byte("not: [valid"))

	_, _, err := GetRESTConfig(path)
	assert.Error(t, err)
}

func TestWaitForFileChange(t *testing.T) {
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
			_, loadedHash, err := GetRESTConfig(path)
			require.NoError(t, err)

			tc.mutate(t, path)

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			changed := WaitForFileChange(ctx, path, loadedHash, pollInterval, func(err error) {
				t.Errorf("unexpected read error: %s", err)
			})
			assert.Equal(t, tc.wantChanged, changed)
		})
	}
}

// Secret volumes update by atomically swapping the ..data symlink, so the watched path never changes but its target does.
func TestWaitForFileChangeSecretVolumeSymlinkSwap(t *testing.T) {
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

	_, loadedHash, err := GetRESTConfig(path)
	require.NoError(t, err)

	tmp := filepath.Join(dir, "..data_tmp")
	require.NoError(t, os.Symlink(filepath.Base(second), tmp))
	require.NoError(t, os.Rename(tmp, data))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.True(t, WaitForFileChange(ctx, path, loadedHash, pollInterval, func(err error) {
		t.Errorf("unexpected read error: %s", err)
	}))
}

func TestWaitForFileChangeRetriesReadErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	writeFile(t, path, kubeconfig("https://one.example.com"))
	_, loadedHash, err := GetRESTConfig(path)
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
	assert.True(t, WaitForFileChange(ctx, path, loadedHash, pollInterval, onError))
	assert.GreaterOrEqual(t, readErrors.Load(), int32(1))
}

func TestWaitForFileChangeStopsOnCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	writeFile(t, path, kubeconfig("https://one.example.com"))
	_, loadedHash, err := GetRESTConfig(path)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.False(t, WaitForFileChange(ctx, path, loadedHash, time.Hour, func(error) {}))
}
