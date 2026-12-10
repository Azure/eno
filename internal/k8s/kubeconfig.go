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

// GetRESTConfig builds a rest config from the kubeconfig file and returns the sha256 of every file it was built from that client-go does not reload on its own: the kubeconfig and, if it references one, the CA file.
// Relative paths in the kubeconfig resolve against the kubeconfig's directory, like kubectl. The CA file is read once and inlined into the config, so the client trusts exactly the bytes that were hashed.
// Client certificate, key and token files are not hashed because client-go already reloads them.
func GetRESTConfig(filename string) (*rest.Config, map[string][32]byte, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get read Kubeconfig file: %w", err)
	}
	raw, err := clientcmd.Load(b)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get get Kubeconfig from file: %w", err)
	}
	for _, cluster := range raw.Clusters {
		cluster.LocationOfOrigin = filename
	}
	for _, authInfo := range raw.AuthInfos {
		authInfo.LocationOfOrigin = filename
	}
	if err := clientcmd.ResolveLocalPaths(raw); err != nil {
		return nil, nil, fmt.Errorf("could not resolve paths in Kubeconfig file: %w", err)
	}
	cfg, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("could not get get Kubeconfig from file: %w", err)
	}

	hashes := map[string][32]byte{filename: sha256.Sum256(b)}
	if cfg.CAFile != "" && len(cfg.CAData) == 0 {
		ca, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, nil, fmt.Errorf("could not read the CA file referenced by the Kubeconfig: %w", err)
		}
		if len(ca) == 0 {
			return nil, nil, fmt.Errorf("the CA file %q referenced by the Kubeconfig is empty", cfg.CAFile)
		}
		hashes[cfg.CAFile] = sha256.Sum256(ca)
		cfg.CAData = ca
		cfg.CAFile = ""
	}
	return cfg, hashes, nil
}

// WaitForFilesChange polls each file in loadedHashes until its contents no longer hash to the hash the caller loaded. It returns true on a change and false when ctx is done. Read errors are reported and retried.
func WaitForFilesChange(ctx context.Context, loadedHashes map[string][32]byte, interval time.Duration, onError func(error)) bool {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
		for filename, loadedHash := range loadedHashes {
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
}
