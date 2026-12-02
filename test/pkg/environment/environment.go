package environment

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	dockerclient "github.com/moby/moby/client"
	"github.com/onsi/ginkgo/v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clusterctl "sigs.k8s.io/cluster-api/cmd/clusterctl/client"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kindconfig "sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	kind "sigs.k8s.io/kind/pkg/cluster"
	"sigs.k8s.io/kind/pkg/cluster/nodeutils"
)

const kindNodeImage = "kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5"

type Environment struct {
	Name       string
	Workload   client.Client
	Management client.Client

	kindProvider   *kind.Provider
	kubeconfigPath string
	tempDir        string
	managerConfig  string
	workerConfig   string
	kindCreated    bool
	clusterCreated bool
	autoscaler     *appsv1.Deployment
}

func (e *Environment) managementName() string { return e.Name + "-mgmt" }

func newTempDir() (string, error) { return os.MkdirTemp("", "capi-e2e-") }

func Start(ctx context.Context) (env *Environment, err error) {
	var id [8]byte
	if _, err = rand.Read(id[:]); err != nil {
		return nil, err
	}
	env = &Environment{Name: "capi-e2e-" + hex.EncodeToString(id[:])}
	env.tempDir, err = newTempDir()
	if err != nil {
		return nil, err
	}
	cleanupEnv := env
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			cleanupEnv.DumpDiagnostics(cleanup)
			if cleanupErr := cleanupEnv.Close(cleanup); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup environment: %w", cleanupErr))
			}
		}
	}()
	env.kindProvider = kind.NewProvider(kind.ProviderWithDocker())
	env.kubeconfigPath = filepath.Join(env.tempDir, "management.kubeconfig")
	ginkgo.By("creating the kind management cluster")
	config := &kindconfig.Cluster{Nodes: []kindconfig.Node{{
		Role: kindconfig.ControlPlaneRole,
		ExtraMounts: []kindconfig.Mount{{
			HostPath: "/var/run/docker.sock", ContainerPath: "/var/run/docker.sock",
		}},
	}}}
	if err = env.kindProvider.Create(env.managementName(),
		kind.CreateWithV1Alpha4Config(config),
		kind.CreateWithNodeImage(kindNodeImage),
		kind.CreateWithKubeconfigPath(env.kubeconfigPath),
		kind.CreateWithWaitForReady(5*time.Minute),
	); err != nil {
		return nil, err
	}
	env.kindCreated = true

	if err = env.loadImages(ctx); err != nil {
		return nil, err
	}
	localConfig, err := os.ReadFile(env.kubeconfigPath)
	if err != nil {
		return nil, err
	}
	env.Management, err = newClient(localConfig)
	if err != nil {
		return nil, err
	}
	if err = env.waitKubeProxy(ctx); err != nil {
		return nil, err
	}
	env.managerConfig, err = env.kindProvider.KubeConfig(env.managementName(), true)
	if err != nil {
		return nil, err
	}
	ginkgo.By(fmt.Sprintf("Management cluster ready; for use run export KUBECONFIG=%s", env.kubeconfigPath))
	ctl, err := installProviders(ctx, env.kubeconfigPath, env.tempDir)
	if err != nil {
		return nil, fmt.Errorf("install CAPI/CAPD/CAPK: %w", err)
	}
	ginkgo.By("clusterctl applied; starting the Kubemark workload cluster")
	env.clusterCreated = true // Also clean up partially created clusters.
	if err = createWorkload(ctx, env.Management, env.Name, "default"); err != nil {
		return nil, err
	}
	ginkgo.By("Kubemark workload submitted; waiting for the workload API")

	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 12*time.Minute, true, func(ctx context.Context) (bool, error) {
		var getErr error
		env.workerConfig, getErr = ctl.GetKubeconfig(ctx, clusterctl.GetKubeconfigOptions{
			Kubeconfig:          clusterctl.Kubeconfig{Path: env.kubeconfigPath},
			WorkloadClusterName: env.Name,
			Namespace:           "default",
		})
		return getErr == nil, nil
	})
	if err != nil {
		return nil, fmt.Errorf("CAPD workload control plane did not produce a kubeconfig: %w", err)
	}

	var hostConfig []byte
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		port, portErr := env.workloadPort(ctx)
		if portErr != nil {
			return false, nil
		}
		var hostErr error
		hostConfig, hostErr = hostKubeconfig(env.workerConfig, port)
		if hostErr != nil {
			return false, hostErr
		}
		env.Workload, hostErr = newClient(hostConfig)
		if hostErr != nil {
			return false, hostErr
		}
		return env.Workload.List(ctx, &corev1.NodeList{}) == nil, nil
	})
	if err != nil {
		return nil, fmt.Errorf("workload API server did not become reachable: %w", err)
	}

	ginkgo.By("workload API reachable; installing Kindnet")
	if err = env.installCNI(ctx); err != nil {
		return nil, err
	}
	workloadKubeconfigPath := filepath.Join(env.tempDir, "workload.kubeconfig")
	if err = os.WriteFile(workloadKubeconfigPath, hostConfig, 0o600); err != nil {
		return nil, fmt.Errorf("write workload kubeconfig: %w", err)
	}
	ginkgo.By(fmt.Sprintf("Workload cluster ready; for use run export KUBECONFIG=%s", workloadKubeconfigPath))
	return env, nil
}

func newClient(kubeconfig []byte) (client.Client, error) {
	restConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	return client.New(restConfig, client.Options{})
}

func (e *Environment) waitKubeProxy(ctx context.Context) error {
	var ready, desired int32
	err := wait.PollUntilContextTimeout(ctx, time.Second, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		daemonSet := &appsv1.DaemonSet{}
		if err := e.Management.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "kube-proxy"}, daemonSet); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		ready, desired = daemonSet.Status.NumberReady, daemonSet.Status.DesiredNumberScheduled
		return desired > 0 && ready == desired, nil
	})
	if err != nil {
		return fmt.Errorf("kube-proxy not ready (%d/%d): %w", ready, desired, err)
	}
	return nil
}

func (e *Environment) loadImages(ctx context.Context) error {
	archive := filepath.Join(e.tempDir, "images.tar")
	command := exec.CommandContext(ctx, "docker", "save", "-o", archive, "localhost/e2e/capk:v0.13.0", "localhost/e2e/kubemark:v1.37.0", "localhost/e2e/autoscaler:dev")
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("save local images: %w: %s", err, output)
	}
	nodes, err := e.kindProvider.ListInternalNodes(e.managementName())
	if err != nil {
		return err
	}
	if len(nodes) != 1 {
		return fmt.Errorf("expected one kind node, got %d", len(nodes))
	}
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	return nodeutils.LoadImageArchive(nodes[0], file)
}

func (e *Environment) workloadPort(ctx context.Context) (string, error) {
	dockerClient, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		return "", err
	}
	defer dockerClient.Close()
	inspection, err := dockerClient.ContainerInspect(ctx, e.Name+"-lb", dockerclient.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	for port, bindings := range inspection.Container.NetworkSettings.Ports {
		if port.String() == "6443/tcp" && len(bindings) != 0 {
			return bindings[0].HostPort, nil
		}
	}
	return "", fmt.Errorf("no published workload API port on %s-lb", e.Name)
}

func (e *Environment) installCNI(ctx context.Context) error {
	objects, err := loadCNIObjects()
	if err != nil {
		return err
	}
	for _, object := range objects {
		if err := e.Workload.Create(ctx, object); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create CNI %s %s: %w", object.GetKind(), object.GetName(), err)
		}
	}
	return nil
}

func loadCNIObjects() ([]*unstructured.Unstructured, error) {
	raw, err := readManifest("kindnet.yaml")
	if err != nil {
		return nil, err
	}
	text := strings.ReplaceAll(string(raw), "${DOCKER_POD_CIDRS}", "192.168.0.0/16")
	text = strings.ReplaceAll(text, "${DOCKER_POD_IPV6_CIDRS}", "fd00:100:96::/48")
	return parseCNIObjects(text)
}

func parseCNIObjects(text string) ([]*unstructured.Unstructured, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(text), 4096)
	var objects []*unstructured.Unstructured
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(object); err != nil {
			if err == io.EOF {
				return objects, nil
			}
			return nil, err
		}
		if len(object.Object) != 0 {
			objects = append(objects, object)
		}
	}
}

func (e *Environment) ScaleUpPods(namespace string) []*corev1.Pod {
	return scaleUpPods(namespace)
}

func (e *Environment) WorkerReplicas(ctx context.Context) (int64, error) {
	md := &unstructured.Unstructured{}
	md.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "MachineDeployment"})
	if err := e.Management.Get(ctx, types.NamespacedName{Namespace: "default", Name: e.Name + "-kubemark-md-0"}, md); err != nil {
		return 0, err
	}
	replicas, _, err := unstructured.NestedInt64(md.Object, "spec", "replicas")
	return replicas, err
}

func (e *Environment) LinkedReadyWorkers(ctx context.Context) (int, error) {
	machines := &unstructured.UnstructuredList{}
	machines.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "MachineList"})
	if err := e.Management.List(ctx, machines, client.InNamespace("default"), client.MatchingLabels{"cluster.x-k8s.io/cluster-name": e.Name}); err != nil {
		return 0, err
	}
	nodes := &corev1.NodeList{}
	if err := e.Workload.List(ctx, nodes, client.MatchingLabels{"autoscaler.example.com/role": "hollow"}); err != nil {
		return 0, err
	}
	ready := map[string]string{}
	for _, node := range nodes.Items {
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				ready[node.Name] = node.Spec.ProviderID
			}
		}
	}
	count := 0
	for _, machine := range machines.Items {
		nodeRef, _, err := unstructured.NestedString(machine.Object, "status", "nodeRef", "name")
		if err != nil {
			return 0, err
		}
		providerID, _, err := unstructured.NestedString(machine.Object, "spec", "providerID")
		if err != nil {
			return 0, err
		}
		if nodeRef != "" && providerID != "" && ready[nodeRef] == providerID {
			count++
		}
	}
	return count, nil
}

func (e *Environment) StartAutoscaler(ctx context.Context) error {
	secret, deployment, err := autoscalerObjects(e.Name, e.managerConfig, e.workerConfig)
	if err != nil {
		return err
	}
	if err := e.Management.Create(ctx, secret); err != nil {
		return err
	}
	if err := e.Management.Create(ctx, deployment); err != nil {
		return err
	}
	e.autoscaler = deployment
	return nil
}

func (e *Environment) DumpDiagnostics(ctx context.Context) {
	if e.Management != nil {
		for _, gvk := range []schema.GroupVersionKind{
			{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "ClusterList"},
			{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "MachineDeploymentList"},
			{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "MachineSetList"},
			{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "MachineList"},
			{Group: "infrastructure.cluster.x-k8s.io", Version: "v1alpha4", Kind: "KubemarkMachineList"},
		} {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(gvk)
			if err := e.Management.List(ctx, list, client.InNamespace("default")); err != nil {
				fmt.Fprintf(ginkgo.GinkgoWriter, "list %s: %v\n", gvk.Kind, err)
				continue
			}
			for _, object := range list.Items {
				if !strings.HasPrefix(object.GetName(), e.Name) {
					continue
				}
				spec, _ := json.Marshal(object.Object["spec"])
				status, _ := json.Marshal(object.Object["status"])
				fmt.Fprintf(ginkgo.GinkgoWriter, "%s %s: spec=%s status=%s\n", object.GetKind(), object.GetName(), spec, status)
			}
		}
		config, err := clientcmd.BuildConfigFromFlags("", e.kubeconfigPath)
		if err != nil {
			fmt.Fprintf(ginkgo.GinkgoWriter, "management log client: %v\n", err)
		}
		var logClient *kubernetes.Clientset
		if config != nil {
			logClient, err = kubernetes.NewForConfig(config)
			if err != nil {
				fmt.Fprintf(ginkgo.GinkgoWriter, "management log client: %v\n", err)
			}
		}
		pods := &corev1.PodList{}
		if err := e.Management.List(ctx, pods); err == nil {
			for _, pod := range pods.Items {
				if pod.Namespace != "capk-system" && pod.Labels["app"] != "hollow-node" && pod.Namespace != "default" && pod.Labels["k8s-app"] != "kube-proxy" {
					continue
				}
				fmt.Fprintf(ginkgo.GinkgoWriter, "management pod %s/%s: phase=%s containers=%v\n", pod.Namespace, pod.Name, pod.Status.Phase, pod.Status.ContainerStatuses)
				if logClient != nil && len(pod.Spec.Containers) > 0 {
					tail := int64(100)
					log, err := logClient.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{TailLines: &tail}).DoRaw(ctx)
					fmt.Fprintf(ginkgo.GinkgoWriter, "logs %s/%s: %s %v\n", pod.Namespace, pod.Name, log, err)
				}
			}
		}
		events := &corev1.EventList{}
		if err := e.Management.List(ctx, events); err == nil {
			for _, event := range events.Items {
				if event.Type == corev1.EventTypeWarning {
					fmt.Fprintf(ginkgo.GinkgoWriter, "management warning %s/%s: %s %s\n", event.Namespace, event.InvolvedObject.Name, event.Reason, event.Message)
				}
			}
		}
	}
	if e.Workload != nil {
		nodes := &corev1.NodeList{}
		if err := e.Workload.List(ctx, nodes); err == nil {
			for _, node := range nodes.Items {
				fmt.Fprintf(ginkgo.GinkgoWriter, "workload node %s: providerID=%s labels=%v conditions=%v\n", node.Name, node.Spec.ProviderID, node.Labels, node.Status.Conditions)
			}
		}
	}
}

func (e *Environment) Close(_ context.Context) error {
	cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var result error
	if e.autoscaler != nil {
		if err := e.Management.Delete(cleanup, e.autoscaler); err != nil && !apierrors.IsNotFound(err) {
			result = errors.Join(result, fmt.Errorf("delete autoscaler: %w", err))
		}
	}
	if e.clusterCreated && e.Management != nil {
		cluster := &unstructured.Unstructured{}
		cluster.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "Cluster"})
		cluster.SetNamespace("default")
		cluster.SetName(e.Name)
		if err := e.Management.Delete(cleanup, cluster); err != nil && !apierrors.IsNotFound(err) {
			result = errors.Join(result, fmt.Errorf("delete workload cluster: %w", err))
		} else {
			if err := wait.PollUntilContextTimeout(cleanup, 5*time.Second, 4*time.Minute, true, func(ctx context.Context) (bool, error) {
				err := e.Management.Get(cleanup, client.ObjectKeyFromObject(cluster), cluster)
				return apierrors.IsNotFound(err), nil
			}); err != nil {
				result = errors.Join(result, fmt.Errorf("wait for workload deletion: %w", err))
			}
		}
	}
	if e.kindCreated {
		if err := e.kindProvider.Delete(e.managementName(), e.kubeconfigPath); err != nil {
			result = errors.Join(result, fmt.Errorf("delete kind cluster: %w", err))
		}
	}
	if e.tempDir != "" {
		if err := os.RemoveAll(e.tempDir); err != nil {
			result = errors.Join(result, fmt.Errorf("delete temporary files: %w", err))
		}
	}
	return result
}
