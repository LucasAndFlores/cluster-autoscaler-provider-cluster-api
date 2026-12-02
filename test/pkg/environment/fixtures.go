package environment

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func readManifest(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("manifests", name))
}

func autoscalerObjects(name, managementConfig, workloadConfig string) (*corev1.Secret, *appsv1.Deployment, error) {
	template, err := readManifest("autoscaler.yaml")
	if err != nil {
		return nil, nil, err
	}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(strings.ReplaceAll(string(template), "${CLUSTER_NAME}", name)), 4096)
	secret := &corev1.Secret{}
	if err := decoder.Decode(secret); err != nil {
		return nil, nil, err
	}
	secret.Data = map[string][]byte{"management": []byte(managementConfig), "workload": []byte(workloadConfig)}
	deployment := &appsv1.Deployment{}
	if err := decoder.Decode(deployment); err != nil {
		return nil, nil, err
	}
	return secret, deployment, nil
}

func workloadObjects(name, namespace string) ([]*unstructured.Unstructured, error) {
	template, err := readManifest("cluster-template.yaml")
	if err != nil {
		return nil, err
	}
	text := strings.NewReplacer("${CLUSTER_NAME}", name, "${NAMESPACE}", namespace).Replace(string(template))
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
		objects = append(objects, object)
	}
}

func scaleUpPods(namespace string) []*corev1.Pod {
	pods := make([]*corev1.Pod, 2)
	for i := range pods {
		pods[i] = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("scale-up-%d", i), Namespace: namespace},
			Spec: corev1.PodSpec{
				NodeSelector: map[string]string{"autoscaler.example.com/role": "hollow"},
				Containers: []corev1.Container{{
					Name:  "pause",
					Image: "registry.k8s.io/pause:3.10",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1500m"),
					}},
				}},
			},
		}
	}
	return pods
}

func AnyUnschedulable(pods []corev1.Pod) bool {
	for _, pod := range pods {
		if pod.Spec.NodeName != "" {
			continue
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodScheduled && condition.Reason == "Unschedulable" {
				return true
			}
		}
	}
	return false
}
