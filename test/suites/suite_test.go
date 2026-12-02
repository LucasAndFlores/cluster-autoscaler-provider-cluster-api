//go:build e2e

package suite

import (
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/stdr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlLog "sigs.k8s.io/controller-runtime/pkg/log"

	"k8s.io/autoscaler/cluster-autoscaler/test/pkg/environment"
)

func TestClusterAPIProvider(t *testing.T) {
	if err := os.Chdir(filepath.Join("..")); err != nil {
		t.Fatal(err)
	}
	ctrlLog.SetLogger(stdr.New(log.New(GinkgoWriter, "", 0)))
	RegisterFailHandler(Fail)
	RunSpecs(t, "CAPI Kubemark Scale Up Suite")
}

var env *environment.Environment
var specFailed bool

var _ = ReportAfterEach(func(report SpecReport) {
	if report.Failed() {
		specFailed = true
	}
})

var _ = BeforeSuite(func(ctx SpecContext) {
	By("bootstrapping the management and workload clusters")
	var err error
	env, err = environment.Start(ctx)
	Expect(err).NotTo(HaveOccurred())
	setupCompleted := false
	DeferCleanup(func(ctx SpecContext) {
		if !setupCompleted || specFailed {
			By("capturing CAPI and Kubemark state after failure")
			env.DumpDiagnostics(ctx)
		}
		Expect(env.Close(ctx)).To(Succeed())
	})

	By("verifying the compatibility gate: one linked, Ready hollow worker")
	Eventually(func(g Gomega) {
		g.Expect(env.LinkedReadyWorkers(ctx)).To(Equal(1))
	}, 12*time.Minute, 10*time.Second).Should(Succeed())
	setupCompleted = true
}, NodeTimeout(35*time.Minute))

var _ = Describe("Cluster API provider", Ordered, func() {
	var namespace *corev1.Namespace

	BeforeEach(func(ctx SpecContext) {
		namespace = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "capi-scaleup-"}}
		Expect(env.Workload.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(env.Workload.Delete(ctx, namespace)).To(Succeed())
		})
	})

	It("increases a Kubemark MachineDeployment when a Pod cannot be scheduled", func(ctx SpecContext) {
		By("creating Pods that cannot both fit on the initial hollow worker")
		pods := env.ScaleUpPods(namespace.Name)
		for _, pod := range pods {
			Expect(env.Workload.Create(ctx, pod)).To(Succeed())
		}

		By("observing a genuinely unschedulable Pod before starting the autoscaler")
		Eventually(func(g Gomega) {
			list := &corev1.PodList{}
			g.Expect(env.Workload.List(ctx, list, client.InNamespace(namespace.Name))).To(Succeed())
			g.Expect(environment.AnyUnschedulable(list.Items)).To(BeTrue())
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("starting this branch's autoscaler against the management and workload clusters")
		Expect(env.StartAutoscaler(ctx)).To(Succeed())

		By("waiting for the autoscaler to request a second Machine")
		Eventually(func(g Gomega) {
			g.Expect(env.WorkerReplicas(ctx)).To(Equal(int64(2)))
		}, 10*time.Minute, 10*time.Second).Should(Succeed())

		By("waiting for two CAPI-linked Ready hollow workers")
		Eventually(func(g Gomega) {
			g.Expect(env.LinkedReadyWorkers(ctx)).To(Equal(2))
		}, 12*time.Minute, 10*time.Second).Should(Succeed())

		By("checking both Pods were scheduled onto different hollow workers")
		Eventually(func(g Gomega) {
			names := map[string]bool{}
			for _, expected := range pods {
				pod := &corev1.Pod{}
				g.Expect(env.Workload.Get(ctx, client.ObjectKeyFromObject(expected), pod)).To(Succeed())
				g.Expect(pod.Spec.NodeName).NotTo(BeEmpty())
				names[pod.Spec.NodeName] = true
			}
			g.Expect(names).To(HaveLen(2))
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
	}, SpecTimeout(30*time.Minute))
})
