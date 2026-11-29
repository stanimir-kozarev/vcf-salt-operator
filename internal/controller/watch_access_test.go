/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func accessClient(t *testing.T, answer func(*authorizationv1.ResourceAttributes) (bool, error)) (client.Client, *[]string) {
	return accessClientWith(t, func(a *authorizationv1.ResourceAttributes) (authorizationv1.SubjectAccessReviewStatus, error) {
		allowed, err := answer(a)
		return authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}, err
	})
}

func accessClientWith(t *testing.T,
	answer func(*authorizationv1.ResourceAttributes) (authorizationv1.SubjectAccessReviewStatus, error),
) (client.Client, *[]string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var asked []string
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
			if !ok {
				t.Fatalf("unexpected create of %T", obj)
			}
			a := review.Spec.ResourceAttributes
			asked = append(asked, a.Verb+" "+a.Resource+"."+a.Group+" ns="+a.Namespace)
			status, err := answer(a)
			review.Status = status
			return err
		},
	}).Build()
	return c, &asked
}

func TestCheckWatchAccess_AllowedPasses(t *testing.T) {
	c, asked := accessClient(t, func(*authorizationv1.ResourceAttributes) (bool, error) { return true, nil })
	if err := CheckWatchAccess(context.Background(), c, false); err != nil {
		t.Fatalf("all allowed: %v", err)
	}
	want := []string{
		"list virtualmachines.vmoperator.vmware.com ns=", "watch virtualmachines.vmoperator.vmware.com ns=",
		"list saltkeyconfigs.salt.vcf.io ns=", "watch saltkeyconfigs.salt.vcf.io ns=",
		"list saltminions.salt.vcf.io ns=", "watch saltminions.salt.vcf.io ns=",
	}
	if strings.Join(*asked, "|") != strings.Join(want, "|") {
		t.Fatalf("asked %q, want %q", *asked, want)
	}
}

func TestCheckWatchAccess_NamespacesOnlyWithEnrolment(t *testing.T) {
	c, asked := accessClient(t, func(*authorizationv1.ResourceAttributes) (bool, error) { return true, nil })
	if err := CheckWatchAccess(context.Background(), c, true); err != nil {
		t.Fatalf("all allowed: %v", err)
	}
	got := strings.Join(*asked, "|")
	if !strings.Contains(got, "list namespaces. ns=") || !strings.Contains(got, "watch namespaces. ns=") {
		t.Fatalf("enrolment on: asked %q, want list and watch on namespaces", *asked)
	}
}

func TestCheckWatchAccess_DeniedNamesResourceAndVerb(t *testing.T) {
	c, _ := accessClient(t, func(a *authorizationv1.ResourceAttributes) (bool, error) {
		return a.Resource != "virtualmachines" || a.Verb != "watch", nil
	})
	err := CheckWatchAccess(context.Background(), c, false)
	if err == nil || !strings.Contains(err.Error(), "watch") ||
		!strings.Contains(err.Error(), "virtualmachines.vmoperator.vmware.com") {
		t.Fatalf("watch denied: got %v, want an error naming watch on virtualmachines.vmoperator.vmware.com", err)
	}
}

func TestCheckWatchAccess_ReviewFailureDoesNotBlock(t *testing.T) {
	c, _ := accessClient(t, func(*authorizationv1.ResourceAttributes) (bool, error) {
		return false, errors.New("authorization webhook timed out")
	})
	if err := CheckWatchAccess(context.Background(), c, false); err != nil {
		t.Fatalf("a review that cannot be answered must not stop the manager: %v", err)
	}
}

func TestCheckWatchAccess_AnAuthorizerThatFailedDoesNotBlock(t *testing.T) {
	c, _ := accessClientWith(t, func(*authorizationv1.ResourceAttributes) (authorizationv1.SubjectAccessReviewStatus, error) {
		return authorizationv1.SubjectAccessReviewStatus{EvaluationError: "webhook: context deadline exceeded"}, nil
	})
	if err := CheckWatchAccess(context.Background(), c, false); err != nil {
		t.Fatalf("an authorizer that could not answer must not stop the manager: %v", err)
	}
}
