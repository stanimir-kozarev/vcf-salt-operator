/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stanimir-kozarev/vcf-salt-operator/internal/raasconn"
)

func TestDefaultConnectionMissing(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	present := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "raas-connection", Namespace: "svc-op"}}
	def := raasconn.Default{Namespace: "svc-op", SecretName: "raas-connection"}

	for _, tc := range []struct {
		name    string
		def     raasconn.Default
		objects []client.Object
		want    bool
	}{
		{"service without values", def, nil, true},
		{"service with values", def, []client.Object{present}, false},
		{"no default connection configured", raasconn.Default{}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objects...).Build()
			got, err := DefaultConnectionMissing(context.Background(), c, tc.def)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("want missing=%v, got %v", tc.want, got)
			}
		})
	}
}
