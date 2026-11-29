/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

type evidenceClient struct {
	client.Client
}

func isVM(obj client.Object) (*unstructured.Unstructured, bool) {
	vm, ok := obj.(*unstructured.Unstructured)
	return vm, ok && vm.GroupVersionKind().GroupKind() == virtualMachineGVK.GroupKind()
}

func (c evidenceClient) helper() *VirtualMachineReconciler {
	return &VirtualMachineReconciler{Client: c.Client}
}

func (c evidenceClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if vm, ok := isVM(obj); ok {
		return c.helper().overlayEvidence(ctx, vm)
	}
	return nil
}

func (c evidenceClient) syncEvidence(ctx context.Context, vm *unstructured.Unstructured, evidence map[string]string) error {
	setEvidence(vm, evidence)
	m, err := c.helper().loadMinion(ctx, c.Client, client.ObjectKeyFromObject(vm))
	if err != nil {
		return err
	}
	if len(evidence) == 0 && (m == nil || !ownedBy(m, vm)) {
		return nil
	}
	return c.helper().writeEvidence(ctx, vm, nil, nil)
}

func (c evidenceClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	vm, ok := isVM(obj)
	if !ok {
		return c.Client.Create(ctx, obj, opts...)
	}
	evidence := evidenceOf(vm)
	setEvidence(vm, nil)
	if err := c.Client.Create(ctx, vm, opts...); err != nil {
		return err
	}
	return c.syncEvidence(ctx, vm, evidence)
}

func (c evidenceClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	vm, ok := isVM(obj)
	if !ok {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}
	evidence := evidenceOf(vm)
	if err := c.Client.Patch(ctx, vm, patch, opts...); err != nil {
		return err
	}
	return c.syncEvidence(ctx, vm, evidence)
}

func (c evidenceClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	vm, ok := isVM(obj)
	if !ok {
		return c.Client.Update(ctx, obj, opts...)
	}
	evidence := evidenceOf(vm)
	if err := c.Client.Update(ctx, vm, opts...); err != nil {
		return err
	}
	return c.syncEvidence(ctx, vm, evidence)
}

func minionOf(ctx context.Context, name, namespace string) *saltv1alpha1.SaltMinion {
	m := &saltv1alpha1.SaltMinion{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, m); err != nil {
		return nil
	}
	return m
}
