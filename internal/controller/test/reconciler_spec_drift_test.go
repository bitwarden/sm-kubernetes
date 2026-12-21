package controller_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sdk "github.com/bitwarden/sdk-go/v2"
	operatorsv1 "github.com/bitwarden/sm-kubernetes/api/v1"
	"github.com/bitwarden/sm-kubernetes/internal/controller/test/testutils"
)

var _ = Describe("BitwardenSecret Reconciler - Spec and Drift Sync", Ordered, ContinueOnFailure, func() {
	var (
		namespace string
		fixture   testutils.TestFixture
		req       reconcile.Request
		values    map[string]string
		fullSyncs int
	)

	BeforeEach(func() {
		fixture = *testutils.NewTestFixture(testContext, envTestRunner)
		namespace = fixture.CreateNamespace()
		req = reconcile.Request{NamespacedName: types.NamespacedName{Name: testutils.BitwardenSecretName, Namespace: namespace}}

		// Mimic the real Sync API: full payload for a zero lastSync, HasChanges=false otherwise.
		// Registered before SetupDefaultCtrlMocks so gomock matches it first.
		full := sdk.SecretsSyncResponse{HasChanges: true}
		values = map[string]string{}
		fullSyncs = 0
		for _, m := range fixture.SecretMap {
			values[m.SecretKeyName] = "value-" + m.BwSecretId
			full.Secrets = append(full.Secrets, sdk.SecretResponse{ID: m.BwSecretId, Key: m.SecretKeyName, OrganizationID: fixture.OrgId, Value: values[m.SecretKeyName]})
		}
		fixture.MockSecrets.EXPECT().Sync(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ string, lastSync *time.Time) (*sdk.SecretsSyncResponse, error) {
				if lastSync == nil || lastSync.IsZero() {
					fullSyncs++
					return &full, nil
				}
				return &sdk.SecretsSyncResponse{HasChanges: false}, nil
			}).AnyTimes()
		fixture.SetupDefaultCtrlMocks(false, nil)

		_, err := fixture.CreateDefaultAuthSecret(namespace)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() { fixture.Cancel() })
	AfterEach(func() { fixture.Teardown() })

	reconcileOnce := func() {
		_, err := fixture.Reconciler.Reconcile(fixture.Ctx, req)
		Expect(err).NotTo(HaveOccurred())
	}

	// The fixture client reads from the manager's informer cache, the same one the reconciler uses.
	// Each write retries on conflict, then waits until a fresh cached read shows it.
	setLastSync := func(t time.Time) {
		Eventually(func(g Gomega) {
			bw := &operatorsv1.BitwardenSecret{}
			g.Expect(fixture.K8sClient.Get(fixture.Ctx, req.NamespacedName, bw)).To(Succeed())
			bw.Status.LastSuccessfulSyncTime = metav1.Time{Time: t}
			g.Expect(fixture.K8sClient.Status().Update(fixture.Ctx, bw)).To(Succeed())
		}).Should(Succeed())
		Eventually(func(g Gomega) {
			bw := &operatorsv1.BitwardenSecret{}
			g.Expect(fixture.K8sClient.Get(fixture.Ctx, req.NamespacedName, bw)).To(Succeed())
			g.Expect(bw.Status.LastSuccessfulSyncTime.Time.Equal(t)).To(BeTrue())
		}).Should(Succeed())
	}

	updateMap := func(m []operatorsv1.SecretMap) {
		Eventually(func(g Gomega) {
			bw := &operatorsv1.BitwardenSecret{}
			g.Expect(fixture.K8sClient.Get(fixture.Ctx, req.NamespacedName, bw)).To(Succeed())
			bw.Spec.SecretMap = m
			g.Expect(fixture.K8sClient.Update(fixture.Ctx, bw)).To(Succeed())
		}).Should(Succeed())
		Eventually(func(g Gomega) {
			bw := &operatorsv1.BitwardenSecret{}
			g.Expect(fixture.K8sClient.Get(fixture.Ctx, req.NamespacedName, bw)).To(Succeed())
			g.Expect(bw.Spec.SecretMap).To(HaveLen(len(m)))
		}).Should(Succeed())
	}

	targetData := func(g Gomega) map[string][]byte {
		s := &corev1.Secret{}
		g.Expect(fixture.K8sClient.Get(fixture.Ctx, types.NamespacedName{Name: testutils.SynchronizedSecretName, Namespace: namespace}, s)).To(Succeed())
		return s.Data
	}

	It("adds a key newly added to the map", func() {
		n := len(fixture.SecretMap)
		_, err := fixture.CreateDefaultBitwardenSecret(namespace, fixture.SecretMap[:n-1])
		Expect(err).NotTo(HaveOccurred())
		reconcileOnce()
		Eventually(func(g Gomega) { g.Expect(targetData(g)).To(HaveLen(n - 1)) }).Should(Succeed())

		updateMap(fixture.SecretMap)
		setLastSync(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
		reconcileOnce()

		Eventually(func(g Gomega) {
			g.Expect(targetData(g)).To(HaveKey(fixture.SecretMap[n-1].SecretKeyName))
		}).WithTimeout(3 * time.Second).Should(Succeed())
	})

	It("removes a key removed from the map", func() {
		n := len(fixture.SecretMap)
		_, err := fixture.CreateDefaultBitwardenSecret(namespace, fixture.SecretMap)
		Expect(err).NotTo(HaveOccurred())
		reconcileOnce()
		Eventually(func(g Gomega) { g.Expect(targetData(g)).To(HaveLen(n)) }).Should(Succeed())

		updateMap(fixture.SecretMap[:n-1])
		setLastSync(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
		reconcileOnce()

		Eventually(func(g Gomega) {
			g.Expect(targetData(g)).NotTo(HaveKey(fixture.SecretMap[n-1].SecretKeyName))
		}).WithTimeout(3 * time.Second).Should(Succeed())
	})

	It("corrects a hand edit to the target Secret", func() {
		_, err := fixture.CreateDefaultBitwardenSecret(namespace, fixture.SecretMap)
		Expect(err).NotTo(HaveOccurred())
		reconcileOnce()

		key := fixture.SecretMap[0].SecretKeyName
		Eventually(func(g Gomega) {
			g.Expect(targetData(g)).To(HaveKey(key))
		}).Should(Succeed())
		Eventually(func(g Gomega) {
			sec := &corev1.Secret{}
			g.Expect(fixture.K8sClient.Get(fixture.Ctx, types.NamespacedName{Name: testutils.SynchronizedSecretName, Namespace: namespace}, sec)).To(Succeed())
			sec.Data[key] = []byte("hand-edited")
			g.Expect(fixture.K8sClient.Update(fixture.Ctx, sec)).To(Succeed())
		}).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(string(targetData(g)[key])).To(Equal("hand-edited"))
		}).Should(Succeed())

		setLastSync(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
		reconcileOnce()

		Eventually(func(g Gomega) {
			g.Expect(string(targetData(g)[key])).To(Equal(values[key]))
		}).WithTimeout(3 * time.Second).Should(Succeed())
	})

	It("does not request a full sync when nothing changed", func() {
		_, err := fixture.CreateDefaultBitwardenSecret(namespace, fixture.SecretMap)
		Expect(err).NotTo(HaveOccurred())
		reconcileOnce()
		Eventually(func(g Gomega) { g.Expect(targetData(g)).To(HaveLen(len(fixture.SecretMap))) }).Should(Succeed())

		setLastSync(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
		reconcileOnce()

		Expect(fullSyncs).To(Equal(1))
	})
})
