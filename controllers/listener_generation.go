package controllers

import (
	"strconv"

	"github.com/infinispan/infinispan-operator/controllers/constants"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// reconcileOnServer determines if a resource must be reconciled on the Infinispan server, or if the latest spec change
// was made by the ConfigListener and therefore already reflects the server state.
//
// The ConfigListener sets the listener-generation annotation to the generation the resource has after its own update,
// so the two values are equal when the spec was last changed by the ConfigListener. An annotation greater than the
// resource generation was not written for this object: metadata.generation restarts at 1 when a resource is re-created,
// e.g. by a Velero restore or a GitOps re-sync, whereas annotations are preserved. In that case the resource is
// reconciled on the server so that missing caches/schemas are created.
func reconcileOnServer(obj metav1.Object) bool {
	if val, exists := obj.GetAnnotations()[constants.ListenerAnnotationGeneration]; exists {
		generation, _ := strconv.ParseInt(val, 10, 64)
		return generation != obj.GetGeneration()
	}
	return true
}

// hasStaleListenerGeneration returns true if the listener-generation annotation is greater than the resource generation,
// which means it was written for a previous incarnation of the resource and must be removed. Otherwise, once the
// re-created resource is updated by a user, the generation could match the stale annotation and the update would
// not be applied on the server.
func hasStaleListenerGeneration(obj metav1.Object) bool {
	if val, exists := obj.GetAnnotations()[constants.ListenerAnnotationGeneration]; exists {
		generation, err := strconv.ParseInt(val, 10, 64)
		return err == nil && generation > obj.GetGeneration()
	}
	return false
}
