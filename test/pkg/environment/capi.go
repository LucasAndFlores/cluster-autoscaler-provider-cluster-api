package environment

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/clientcmd"
	clusterctl "sigs.k8s.io/cluster-api/cmd/clusterctl/client"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const capkImage = "localhost/e2e/capk:v0.13.0"

func patchCAPKComponents(original []byte) ([]byte, error) {
	const originalImage = "        image: quay.io/cluster-api-provider-kubemark/cluster-api-kubemark-controller-amd64:latest\n        imagePullPolicy: Always"
	const leaderArg = "        - --leader-elect\n"
	content := string(original)
	if strings.Count(content, originalImage) != 1 || strings.Count(content, leaderArg) != 1 {
		return nil, fmt.Errorf("unexpected CAPK v0.13.0 release manifest")
	}
	content = strings.Replace(content, originalImage, "        image: "+capkImage+"\n        imagePullPolicy: IfNotPresent", 1)
	content = strings.Replace(content, leaderArg, leaderArg+"        - --kubemark-image=localhost/e2e/kubemark\n", 1)
	return []byte(content), nil
}

func writeLocalCAPK(tempDir string) (string, error) {
	providerDir := filepath.Join(tempDir, "infrastructure-kubemark", "v0.13.0")
	if err := os.MkdirAll(providerDir, 0o700); err != nil {
		return "", err
	}
	for _, asset := range []string{"infrastructure-components.yaml", "metadata.yaml"} {
		contents, err := readManifest(filepath.Join("infrastructure-kubemark", "v0.13.0", asset))
		if err != nil {
			return "", err
		}
		if asset == "infrastructure-components.yaml" {
			contents, err = patchCAPKComponents(contents)
			if err != nil {
				return "", err
			}
		}
		if err := os.WriteFile(filepath.Join(providerDir, asset), contents, 0o600); err != nil {
			return "", err
		}
	}
	configPath := filepath.Join(tempDir, "clusterctl.yaml")
	template, err := readManifest("clusterctl.yaml")
	if err != nil {
		return "", err
	}
	config := strings.ReplaceAll(string(template), "${CAPK_COMPONENTS_PATH}", filepath.Join(providerDir, "infrastructure-components.yaml"))
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		return "", err
	}
	return configPath, nil
}

func installProviders(ctx context.Context, kubeconfigPath, tempDir string) (clusterctl.Client, error) {
	configPath, err := writeLocalCAPK(tempDir)
	if err != nil {
		return nil, err
	}
	ctl, err := clusterctl.New(ctx, configPath)
	if err != nil {
		return nil, err
	}
	_, err = ctl.Init(ctx, clusterctl.InitOptions{
		Kubeconfig:              clusterctl.Kubeconfig{Path: kubeconfigPath},
		CoreProvider:            "cluster-api:v1.14.4",
		BootstrapProviders:      []string{"kubeadm:v1.14.4"},
		ControlPlaneProviders:   []string{"kubeadm:v1.14.4"},
		InfrastructureProviders: []string{"docker:v1.14.4", "kubemark:v0.13.0"},
		WaitProviders:           true,
		WaitProviderTimeout:     5 * time.Minute,
	})
	return ctl, err
}

func createWorkload(ctx context.Context, management client.Client, name, namespace string) error {
	objects, err := workloadObjects(name, namespace)
	if err != nil {
		return err
	}
	for _, object := range objects {
		var lastErr error
		err := wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
			lastErr = management.Create(ctx, object)
			if lastErr == nil {
				return true, nil
			}
			if retryableWebhookError(lastErr) {
				return false, nil
			}
			return false, lastErr
		})
		if err != nil {
			return fmt.Errorf("create %s %s: %w (last API error: %v)", object.GetKind(), object.GetName(), err, lastErr)
		}
	}
	return nil
}

func retryableWebhookError(err error) bool {
	return apierrors.IsInternalError(err) && strings.Contains(err.Error(), "failed calling webhook") && strings.Contains(err.Error(), "connect: connection refused")
}

func hostKubeconfig(original, port string) ([]byte, error) {
	config, err := clientcmd.Load([]byte(original))
	if err != nil {
		return nil, err
	}
	for _, cluster := range config.Clusters {
		cluster.Server = "https://127.0.0.1:" + port
	}
	return clientcmd.Write(*config)
}
