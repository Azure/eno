package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// GetRESTConfig builds a rest config from the kubeconfig file and returns the sha256 of the exact bytes it was built from, so callers can detect later changes without a read race.
func GetRESTConfig(filename string) (*rest.Config, [32]byte, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("could not get read Kubeconfig file: %w", err)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(b)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("could not get get Kubeconfig from file: %w", err)
	}
	return cfg, sha256.Sum256(b), nil
}

// WaitForFileChange polls filename until its contents no longer hash to loadedHash, the hash of the bytes the caller loaded. It returns true on a change and false when ctx is done. Read errors are reported and retried.
func WaitForFileChange(ctx context.Context, filename string, loadedHash [32]byte, interval time.Duration, onError func(error)) bool {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
		b, err := os.ReadFile(filename)
		if err != nil {
			onError(err)
			continue
		}
		if sha256.Sum256(b) != loadedHash {
			return true
		}
	}
}
