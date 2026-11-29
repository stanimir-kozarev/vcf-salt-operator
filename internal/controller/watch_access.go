/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"fmt"
	"slices"

	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

type watchedResource struct {
	group    string
	resource string
}

func (r watchedResource) String() string {
	return r.resource + "." + r.group
}

var watchedResources = []watchedResource{
	{virtualMachineGVK.Group, "virtualmachines"},
	{"salt.vcf.io", "saltkeyconfigs"},
	{"salt.vcf.io", "saltminions"},
}

func CheckWatchAccess(ctx context.Context, c client.Client, enrolment bool) error {
	log := logf.FromContext(ctx)
	resources := watchedResources
	if enrolment {
		resources = append(slices.Clip(resources), watchedResource{"", "namespaces"})
	}
	for _, r := range resources {
		for _, verb := range []string{"list", "watch"} {
			review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{Group: r.group, Resource: r.resource, Verb: verb},
			}}
			if err := c.Create(ctx, review); err != nil {
				log.Error(err, "Could not check the manager's access, starting anyway", "verb", verb, "resource", r.String())
				continue
			}
			if review.Status.Allowed {
				continue
			}
			if review.Status.EvaluationError != "" {
				log.Info("Could not check the manager's access, starting anyway", "verb", verb, "resource", r.String(),
					"evaluationError", review.Status.EvaluationError)
				continue
			}
			return fmt.Errorf("the manager may not %s %s in all namespaces and cannot watch them without it, "+
				"grant it in the manager's ClusterRole", verb, r)
		}
	}
	return nil
}
