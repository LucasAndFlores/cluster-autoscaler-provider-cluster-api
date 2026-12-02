package environment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	kind "sigs.k8s.io/kind/pkg/cluster"
)

func TestEnvironment(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Local CAPI Environment")
}

func TestMain(m *testing.M) {
	if err := os.Chdir(filepath.Join("..", "..")); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestWaitKubeProxy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		desired int32
		ready   int32
		wantErr bool
	}{
		{name: "ready", desired: 1, ready: 1},
		{name: "not ready", desired: 1, ready: 0, wantErr: true},
		{name: "not scheduled", desired: 0, ready: 0, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemonSet := &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-proxy", Namespace: "kube-system"},
				Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: tc.desired, NumberReady: tc.ready},
			}
			env := &Environment{Management: fake.NewClientBuilder().WithObjects(daemonSet).Build()}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := env.waitKubeProxy(ctx)
			if tc.wantErr && (err == nil || !strings.Contains(err.Error(), "kube-proxy")) {
				t.Fatalf("want kube-proxy readiness error, got %v", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("kube-proxy is ready: %v", err)
			}
		})
	}
}

func TestStartAutoscalerUsesImageBinary(t *testing.T) {
	env := &Environment{Name: "capi-e2e-example", Management: fake.NewClientBuilder().Build()}
	if err := env.StartAutoscaler(context.Background()); err != nil {
		t.Fatal(err)
	}
	deployment := &appsv1.Deployment{}
	if err := env.Management.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "capi-e2e-example-autoscaler"}, deployment); err != nil {
		t.Fatal(err)
	}
	containers := deployment.Spec.Template.Spec.Containers
	if len(containers) != 1 || len(containers[0].Command) != 1 || containers[0].Command[0] != "/cluster-autoscaler-provider-capi" {
		t.Fatalf("autoscaler must run image binary before flags: %v", containers)
	}
	if len(containers[0].Args) == 0 || containers[0].Args[0] != "--cloud-provider=clusterapi" {
		t.Fatalf("autoscaler flags were lost: %v", containers[0].Args)
	}
}

func TestAutoscalerObjectsIncludeKubeconfigsAndDeployment(t *testing.T) {
	secret, deployment, err := autoscalerObjects("capi-e2e-example", "management-config", "workload-config")
	if err != nil {
		t.Fatal(err)
	}
	if secret.Name != "capi-e2e-example-kubeconfigs" || secret.Namespace != "default" ||
		string(secret.Data["management"]) != "management-config" || string(secret.Data["workload"]) != "workload-config" {
		t.Fatalf("unexpected autoscaler Secret: %#v", secret)
	}
	if deployment.Name != "capi-e2e-example-autoscaler" || deployment.Namespace != "default" || *deployment.Spec.Replicas != 1 {
		t.Fatalf("unexpected autoscaler Deployment: %#v", deployment)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if container.Image != "localhost/e2e/autoscaler:dev" || container.ImagePullPolicy != corev1.PullIfNotPresent ||
		len(container.Command) != 1 || container.Command[0] != "/cluster-autoscaler-provider-capi" ||
		!slices.Contains(container.Args, "--node-group-auto-discovery=clusterapi:namespace=default,clusterName=capi-e2e-example") ||
		!slices.Contains(container.Args, "--kubeconfig=/etc/kube/workload") || !slices.Contains(container.Args, "--cloud-config=/etc/kube/management") {
		t.Fatalf("unexpected autoscaler container: %#v", container)
	}
	if deployment.Spec.Template.Spec.Volumes[0].Secret.SecretName != secret.Name {
		t.Fatalf("Deployment does not mount the kubeconfig Secret: %#v", deployment.Spec.Template.Spec.Volumes)
	}
}

func TestCloseReportsAllCleanupFailuresAndRemovesTemporaryFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cleanup")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	deploymentErr := errors.New("deployment deletion failed")
	clusterErr := errors.New("workload deletion failed")
	env := &Environment{
		Name:           "capi-e2e-example",
		tempDir:        path,
		clusterCreated: true,
		autoscaler:     &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "capi-e2e-example-autoscaler", Namespace: "default"}},
		Management: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return deploymentErr
				}
				return clusterErr
			},
		}).Build(),
	}
	err := env.Close(context.Background())
	if !errors.Is(err, deploymentErr) || !errors.Is(err, clusterErr) {
		t.Fatalf("cleanup must report both errors, got %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary directory still exists after cleanup: %v", err)
	}
}

func TestCloseDoesNotDeleteKindClusterItDidNotCreate(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\necho called >> \"$DOCKER_CALLS\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CALLS", filepath.Join(dir, "calls"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	env := &Environment{Name: "capi-e2e-collision", kindProvider: kind.NewProvider(kind.ProviderWithDocker()), kubeconfigPath: filepath.Join(dir, "kubeconfig")}
	if err := env.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatalf("tried to delete a kind cluster not created by this run: %v", err)
	}
}

func TestTempDirectoryUsesTMPDIR(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	dir, err := newTempDir()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if filepath.Dir(dir) != base {
		t.Fatalf("temporary directory %q is not under TMPDIR %q", dir, base)
	}
}

func TestReadManifestUsesWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("manifests", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("manifests", "kindnet.yaml"), []byte("local manifest"), 0o600); err != nil {
		t.Fatal(err)
	}
	contents, err := readManifest("kindnet.yaml")
	if err != nil || string(contents) != "local manifest" {
		t.Fatalf("read manifest relative to working directory: %q, %v", contents, err)
	}
}

func TestVersionedCAPKComponentsCanBePatched(t *testing.T) {
	original, err := readManifest("infrastructure-kubemark/v0.13.0/infrastructure-components.yaml")
	if err != nil {
		t.Fatal(err)
	}
	updated, err := patchCAPKComponents(original)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original), "kind: CustomResourceDefinition") || !strings.Contains(string(updated), "kind: CustomResourceDefinition") {
		t.Fatal("CAPK CRDs must be preserved")
	}
	if !strings.Contains(string(updated), "image: localhost/e2e/capk:v0.13.0") || !strings.Contains(string(updated), "--kubemark-image=localhost/e2e/kubemark") {
		t.Fatal("local CAPK images were not configured")
	}
}

func TestLocalCAPKReleaseFiles(t *testing.T) {
	configPath, err := writeLocalCAPK(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	componentsPath := filepath.Join(filepath.Dir(configPath), "infrastructure-kubemark", "v0.13.0", "infrastructure-components.yaml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), "url: "+componentsPath+"\n") {
		t.Fatalf("clusterctl config does not point to local components: %s", config)
	}
	components, err := os.ReadFile(componentsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(components), "image: localhost/e2e/capk:v0.13.0") {
		t.Fatal("copied components do not use local CAPK image")
	}
	metadata, err := os.ReadFile(filepath.Join(filepath.Dir(componentsPath), "metadata.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	upstreamMetadata, err := readManifest("infrastructure-kubemark/v0.13.0/metadata.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(metadata, upstreamMetadata) {
		t.Fatal("copied metadata differs from the versioned release")
	}
}

func TestVersionedKindnetUsesWorkloadCIDRs(t *testing.T) {
	objects, err := loadCNIObjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 4 {
		t.Fatalf("got %d Kindnet objects, want 4", len(objects))
	}
	for _, object := range objects {
		if object.GetKind() != "DaemonSet" {
			continue
		}
		data, err := object.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"value":"192.168.0.0/16,fd00:100:96::/48"`) {
			t.Fatalf("Kindnet DaemonSet has wrong POD_SUBNET: %s", data)
		}
		return
	}
	t.Fatal("Kindnet DaemonSet not found")
}

var _ = Describe("scale-up fixtures", func() {
	It("keeps the kind management cluster separate from the CAPI workload", func() {
		env := &Environment{Name: "capi-e2e-example"}
		Expect(env.managementName()).To(Equal("capi-e2e-example-mgmt"))
		Expect(env.managementName()).NotTo(Equal(env.Name))
		objects, err := workloadObjects(env.Name, "default")
		Expect(err).NotTo(HaveOccurred())
		Expect(objects[0].GetName()).To(Equal(env.Name))
	})

	It("creates two Pods that need different two-CPU hollow workers", func() {
		pods := scaleUpPods("workload")
		Expect(pods).To(HaveLen(2))
		for _, pod := range pods {
			Expect(pod.Namespace).To(Equal("workload"))
			Expect(pod.Spec.NodeSelector).To(Equal(map[string]string{"autoscaler.example.com/role": "hollow"}))
			Expect(pod.Spec.Containers).To(HaveLen(1))
			Expect(pod.Spec.Containers[0].Resources.Requests.Cpu().Cmp(resource.MustParse("1500m"))).To(Equal(0))
		}
		Expect(pods[0].Name).NotTo(Equal(pods[1].Name))
	})

	It("detects whichever pressure Pod becomes unschedulable", func() {
		pods := []corev1.Pod{
			{Spec: corev1.PodSpec{NodeName: "hollow-0"}},
			{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Reason: "Unschedulable"}}}},
		}
		Expect(AnyUnschedulable(pods)).To(BeTrue())
		pods[0], pods[1] = pods[1], pods[0]
		Expect(AnyUnschedulable(pods)).To(BeTrue())
		pods[0].Status.Conditions = nil
		Expect(AnyUnschedulable(pods)).To(BeFalse())
	})

	It("caps the Kubemark MachineDeployment at two replicas and configures its capacity", func() {
		objects, err := workloadObjects("local", "default")
		Expect(err).NotTo(HaveOccurred())
		var md, template *unstructured.Unstructured
		for _, object := range objects {
			switch object.GetKind() {
			case "MachineDeployment":
				md = object
			case "KubemarkMachineTemplate":
				template = object
			}
		}
		Expect(md).NotTo(BeNil())
		Expect(template).NotTo(BeNil())
		Expect(md.GetAnnotations()).To(HaveKeyWithValue("cluster.x-k8s.io/cluster-api-autoscaler-node-group-min-size", "1"))
		Expect(md.GetAnnotations()).To(HaveKeyWithValue("cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size", "2"))
		replicas, found, err := unstructured.NestedInt64(md.Object, "spec", "replicas")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(replicas).To(Equal(int64(1)))
		labels, found, err := unstructured.NestedStringMap(template.Object, "spec", "template", "spec", "kubemarkOptions", "nodeLabels")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(labels).To(HaveKeyWithValue("autoscaler.example.com/role", "hollow"))
		cpu, found, err := unstructured.NestedString(template.Object, "spec", "template", "spec", "kubemarkOptions", "extendedResources", "cpu")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(cpu).To(Equal("2"))
	})

	It("renders objects without changing the Docker control-plane infrastructure", func() {
		objects, err := workloadObjects("local", "test-namespace")
		Expect(err).NotTo(HaveOccurred())
		Expect(objects).To(HaveLen(7))
		for _, object := range objects {
			Expect(object.GetNamespace()).To(Equal("test-namespace"))
			Expect(object.GetName()).To(ContainSubstring("local"))
		}
		var dockerCluster *unstructured.Unstructured
		for _, object := range objects {
			if object.GetKind() == "DockerCluster" {
				dockerCluster = object
			}
		}
		Expect(dockerCluster).NotTo(BeNil())
	})

	It("redirects only the CAPK manager image and hollow image", func() {
		original := []byte("kind: CustomResourceDefinition\nmetadata:\n  name: kubemarkmachines.infrastructure.cluster.x-k8s.io\n---\n" +
			"kind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n" +
			"      - args:\n        - --leader-elect\n        command:\n        - /manager\n" +
			"        image: quay.io/cluster-api-provider-kubemark/cluster-api-kubemark-controller-amd64:latest\n" +
			"        imagePullPolicy: Always\n        name: manager\n")
		patched, err := patchCAPKComponents(original)
		Expect(err).NotTo(HaveOccurred())
		Expect(bytes.HasPrefix(patched, []byte("kind: CustomResourceDefinition\nmetadata:\n  name: kubemarkmachines.infrastructure.cluster.x-k8s.io\n---\n"))).To(BeTrue())
		Expect(string(patched)).To(ContainSubstring("image: localhost/e2e/capk:v0.13.0\n        imagePullPolicy: IfNotPresent"))
		Expect(string(patched)).To(ContainSubstring("- --kubemark-image=localhost/e2e/kubemark"))
		_, err = patchCAPKComponents([]byte("kind: Deployment\n"))
		Expect(err).To(HaveOccurred())
	})

	It("preserves the CA when connecting to the workload cluster from the host", func() {
		original := `apiVersion: v1
kind: Config
current-context: workload
clusters:
- name: workload
  cluster:
    server: https://local-lb:6443
    certificate-authority-data: Y2E=
contexts:
- name: workload
  context:
    cluster: workload
    user: operator
users:
- name: operator
  user:
    token: test-token
`
		updated, err := hostKubeconfig(original, "42391")
		Expect(err).NotTo(HaveOccurred())
		config, err := clientcmd.Load(updated)
		Expect(err).NotTo(HaveOccurred())
		Expect(config.Clusters["workload"].Server).To(Equal("https://127.0.0.1:42391"))
		Expect(config.Clusters["workload"].CertificateAuthorityData).To(Equal([]byte("ca")))
		Expect(config.Clusters["workload"].InsecureSkipTLSVerify).To(BeFalse())
		_, err = hostKubeconfig("not kubeconfig", "42391")
		Expect(err).To(HaveOccurred())
	})
	It("only retries temporary webhook connection errors", func() {
		unavailable := apierrors.NewInternalError(fmt.Errorf("failed calling webhook \"default.dockercluster\": Post https://capd-webhook-service:443: dial tcp: connect: connection refused"))
		Expect(retryableWebhookError(unavailable)).To(BeTrue())
		Expect(retryableWebhookError(apierrors.NewInternalError(fmt.Errorf("invalid certificate")))).To(BeFalse())
		Expect(retryableWebhookError(fmt.Errorf("dial tcp: connect: connection refused"))).To(BeFalse())
	})
	It("ignores empty YAML documents when loading the workload CNI", func() {
		objects, err := parseCNIObjects("---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: kindnet\n---\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(objects).To(HaveLen(1))
		Expect(objects[0].GetKind()).To(Equal("ConfigMap"))
	})

})
