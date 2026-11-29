/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"bytes"
	"errors"
	"io"
	"os/exec"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const operatorNamespace = "vcf-salt-operator-system"

func renderedAdmissionPolicy() []*unstructured.Unstructured {
	GinkgoHelper()
	ytt, err := exec.LookPath("ytt")
	if err != nil {
		Skip("ytt is not installed")
	}
	out, err := exec.Command(ytt, "-f", "../../config/supervisor-service/bundle/config",
		"--data-value-yaml", "rbac.restrictWrites=true").Output()
	Expect(err).NotTo(HaveOccurred())
	var objs []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); errors.Is(err, io.EOF) {
			break
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		if u.GetAPIVersion() == "admissionregistration.k8s.io/v1" {
			objs = append(objs, u)
		}
	}
	Expect(objs).To(HaveLen(2))
	return objs
}

var _ = Describe("Admission policy for the operator's writes", Ordered, func() {
	var operator client.Client

	BeforeAll(func() {
		for _, obj := range renderedAdmissionPolicy() {
			Expect(apiClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() { _ = apiClient.Delete(ctx, obj) })
		}
		role := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "admission-policy-test-operator"},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create", "update", "patch"}},
				{APIGroups: []string{"vmoperator.vmware.com"}, Resources: []string{"virtualmachines"}, Verbs: []string{"get", "patch", "update"}},
			},
		}
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "admission-policy-test-operator"},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "controller-manager", Namespace: operatorNamespace}},
		}
		for _, obj := range []client.Object{role, binding} {
			Expect(apiClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() { _ = apiClient.Delete(ctx, obj) })
		}
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + operatorNamespace + ":controller-manager",
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + operatorNamespace, "system:authenticated"},
		}
		var err error
		operator, err = client.New(c, client.Options{Scheme: apiClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
	})

	emptyPatch := client.RawPatch(types.MergePatchType, []byte(`{}`))

	It("should refuse the operator a patch of any other Secret and return none of its data", func() {
		ns := newNamespace(ctx, "admission-")
		Expect(apiClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig", Namespace: ns},
			Data: map[string][]byte{"value": []byte("SECRET-OF-ANOTHER-TEAM")}})).To(Succeed())

		Eventually(func() error {
			return operator.Patch(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig", Namespace: ns}}, emptyPatch)
		}).Should(MatchError(ContainSubstring("the operator may write only Secrets named <vm>-salt-bootstrap")))
		got := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig", Namespace: ns}}
		Expect(operator.Patch(ctx, got, emptyPatch)).NotTo(Succeed())
		Expect(got.Data).To(BeEmpty())
		Expect(operator.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "planted", Namespace: ns}})).
			To(MatchError(ContainSubstring("<vm>-salt-bootstrap")))
	})

	It("should let the operator write a bootstrap Secret and leave other identities alone", func() {
		ns := newNamespace(ctx, "admission-")
		bootstrap := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "vm-1" + bootstrapSecretSuffix, Namespace: ns},
			Data: map[string][]byte{"minion.pem": []byte("key")}}
		Expect(operator.Create(ctx, bootstrap)).To(Succeed())
		Expect(operator.Patch(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: bootstrap.Name, Namespace: ns}},
			client.RawPatch(types.MergePatchType, []byte(`{"data":{"minion.pem":"Y2xlYXJlZA=="}}`)))).To(Succeed())

		Expect(apiClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: ns}})).To(Succeed())
		Expect(apiClient.Patch(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: ns}}, emptyPatch)).To(Succeed())
	})

	It("should let the operator change a VM's metadata and refuse a change to its spec", func() {
		ns := newNamespace(ctx, "admission-")
		vm := makeVM("vm-1", ns, map[string]string{AnnotationManaged: annotationTrue})
		Expect(unstructured.SetNestedField(vm.Object, "PoweredOn", "spec", "powerState")).To(Succeed())
		Expect(apiClient.Create(ctx, vm)).To(Succeed())
		bare := makeVM("vm-2", ns, nil)
		Expect(apiClient.Create(ctx, bare)).To(Succeed())

		target := func(name string) *unstructured.Unstructured {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(virtualMachineGVK)
			u.SetName(name)
			u.SetNamespace(ns)
			return u
		}
		metadataPatch := client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"annotations":{"salt.vcf.io/health":"Healthy: x"},"finalizers":["`+saltFinalizer+`"]}}`))
		Eventually(func() error {
			return operator.Patch(ctx, target("vm-1"), client.RawPatch(types.MergePatchType,
				[]byte(`{"spec":{"powerState":"PoweredOff"}}`)))
		}).Should(MatchError(ContainSubstring("the operator may change only the metadata of a VirtualMachine")))
		Expect(operator.Patch(ctx, target("vm-2"), client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"powerState":"PoweredOff"}}`)))).
			To(MatchError(ContainSubstring("the operator may change only the metadata of a VirtualMachine")))
		for _, name := range []string{"vm-1", "vm-2"} {
			Expect(operator.Patch(ctx, target(name), metadataPatch)).To(Succeed())
			Expect(apiClient.Patch(ctx, target(name), client.RawPatch(types.MergePatchType,
				[]byte(`{"metadata":{"finalizers":null}}`)))).To(Succeed())
		}
		Expect(apiClient.Patch(ctx, target("vm-1"), client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"powerState":"PoweredOff"}}`)))).To(Succeed())
	})
})
